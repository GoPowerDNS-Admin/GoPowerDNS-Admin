package dnssec

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/miekg/dns"
	"github.com/rs/zerolog/log"
)

const (
	chainTimeout     = 2 * time.Second
	chainHTTPTimeout = 60 * time.Second
	edns0BufSize     = 4096
)

// rootServers lists the IPv4 addresses of a.root-servers.net through
// m.root-servers.net. The chain walk tries them in order until one answers.
// They are only used to start the walk. The first query fetches the current
// root server addresses, and every later root query uses those.
// Source: https://www.internic.net/domain/named.root.
var rootServers = []string{
	"198.41.0.4:53",
	"170.247.170.2:53",
	"192.33.4.12:53",
	"199.7.91.13:53",
	"192.203.230.10:53",
	"192.5.5.241:53",
	"192.112.36.4:53",
	"198.97.190.53:53",
	"192.36.148.17:53",
	"192.58.128.30:53",
	"193.0.14.129:53",
	"199.7.83.42:53",
	"202.12.27.33:53",
}

// exchanger is the interface used to send a DNS message and receive a reply.
// The production implementation uses dns.Client; tests inject a fake.
type exchanger interface {
	Exchange(m *dns.Msg, server string) (*dns.Msg, time.Duration, error)
}

// realExchanger wraps dns.Client to implement exchanger.
type realExchanger struct{ c *dns.Client }

func (r *realExchanger) Exchange(m *dns.Msg, server string) (*dns.Msg, time.Duration, error) {
	return r.c.Exchange(m, server)
}

// Status values of a ChainLink.
const (
	linkStatusOK      = "ok"
	linkStatusMissing = "missing"
	linkStatusError   = "error"
)

// ChainLink represents one delegation level in the DNSSEC trust chain.
type ChainLink struct {
	Zone   string `json:"zone"`
	Status string `json:"status"`
	Detail string `json:"detail"`
}

// ChainResult is the JSON response for the trust chain check endpoint.
type ChainResult struct {
	Valid  bool        `json:"valid"`
	Links  []ChainLink `json:"links"`
	Reason string      `json:"reason,omitempty"`
}

// CheckChain performs a full DNSSEC trust chain walk from the DNS root down to
// the requested zone and returns the result as JSON.
// Handles GET /zone/edit/:name/dnssec/chain.
func (s *Service) CheckChain(c fiber.Ctx) error {
	zoneName, err := s.zoneNameFromParam(c)
	if err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"success": false, "message": err.Error()})
	}

	if !s.canAccessZone(c, zoneName) {
		return c.Status(fiber.StatusForbidden).JSON(fiber.Map{"success": false, "message": "access denied"})
	}

	ctx, cancel := context.WithTimeout(context.Background(), chainHTTPTimeout)
	defer cancel()

	ex := &realExchanger{c: &dns.Client{Timeout: chainTimeout}}
	result := walkChain(ctx, zoneName, ex)

	log.Info().
		Str("zone", zoneName).
		Bool("valid", result.Valid).
		Int("links", len(result.Links)).
		Msg("DNSSEC chain check completed")

	return c.JSON(fiber.Map{"success": true, "chain": result})
}

// chainWalker holds the state of one chain walk. It remembers which servers
// failed, so later queries try them last instead of waiting on them again.
type chainWalker struct {
	ex            exchanger
	lookupHost    func(ctx context.Context, host string) ([]string, error)
	lookupTimeout time.Duration
	failed        map[string]bool
}

func newChainWalker(ex exchanger) *chainWalker {
	return &chainWalker{
		ex:            ex,
		lookupHost:    net.DefaultResolver.LookupHost,
		lookupTimeout: chainTimeout,
		failed:        map[string]bool{},
	}
}

// walkChain walks from the root down to zoneName, verifying that each
// delegation has a DS record published at the parent.
func walkChain(ctx context.Context, zoneName string, ex exchanger) ChainResult {
	w := newChainWalker(ex)

	// Build the list of zones to verify from root down.
	// e.g. "dev.eqipe.cloud." → [".", "cloud.", "eqipe.cloud.", "dev.eqipe.cloud."]
	labels := dns.SplitDomainName(strings.TrimSuffix(zoneName, "."))

	zones := make([]string, 0, len(labels)+1)
	zones = append(zones, ".")

	for i := len(labels) - 1; i >= 0; i-- {
		zones = append(zones, strings.Join(labels[i:], ".")+".")
	}

	var links []ChainLink

	// Walk each delegation level: check that the child zone has a DS record
	// in the parent, starting from the root.
	// The root itself is the trust anchor — we skip the DS check for ".".
	servers := rootServers

	for i := 1; i < len(zones); i++ {
		child := zones[i]
		parent := zones[i-1]

		link, nextServers := w.checkDelegation(ctx, child, parent, servers)
		links = append(links, link)

		if link.Status != linkStatusOK {
			return ChainResult{
				Valid:  false,
				Links:  links,
				Reason: fmt.Sprintf("chain broken at %s: %s", child, link.Detail),
			}
		}

		if len(nextServers) > 0 {
			servers = nextServers
		}
	}

	return ChainResult{Valid: true, Links: links}
}

// checkDelegation verifies that a DS record for child exists at the parent,
// querying through servers (nameservers that know about the parent zone).
// Returns the ChainLink result and the authoritative nameservers of the child
// zone (to use for the next level).
func (w *chainWalker) checkDelegation(
	ctx context.Context, child, parent string, servers []string,
) (ChainLink, []string) {
	link := ChainLink{Zone: child}

	parentNS, err := w.findAuthNS(ctx, parent, servers)
	if err != nil {
		link.Status = linkStatusError
		link.Detail = fmt.Sprintf("could not find authoritative NS for %s: %v", parent, err)

		return link, nil
	}

	ds, answeredBy, err := w.queryDS(ctx, child, parentNS)
	if err != nil {
		link.Status = linkStatusError
		link.Detail = fmt.Sprintf("DS query for %s at parent %s failed: %v", child, parent, err)

		return link, nil
	}

	if len(ds) == 0 {
		link.Status = linkStatusMissing
		link.Detail = fmt.Sprintf("no DS record for %s found at parent %s (queried %s)", child, parent, answeredBy)

		return link, nil
	}

	dsStrings := make([]string, 0, len(ds))

	for _, r := range ds {
		dsStrings = append(dsStrings, r.String())
	}

	link.Status = linkStatusOK
	link.Detail = strings.Join(dsStrings, " | ")

	// Best-effort: if the child NS cannot be resolved, the caller reuses the
	// current servers for the next level.
	childNS, _ := w.findAuthNS(ctx, child, parentNS) //nolint:errcheck // non-fatal; caller falls back to parent servers

	return link, childNS
}

// findAuthNS asks servers for the NS records of zone and returns the
// addresses (IP:port) of every nameserver it can resolve. IPv4 addresses
// come first, so IPv6 is only tried once every IPv4 address has failed.
func (w *chainWalker) findAuthNS(ctx context.Context, zone string, servers []string) ([]string, error) {
	m := new(dns.Msg)
	m.SetQuestion(dns.Fqdn(zone), dns.TypeNS)
	m.RecursionDesired = false

	r, _, err := w.exchangeAny(ctx, m, servers)
	if err != nil {
		return nil, err
	}

	var nsNames []string

	for _, rr := range append(r.Answer, r.Ns...) {
		if ns, ok := rr.(*dns.NS); ok {
			nsNames = append(nsNames, ns.Ns)
		}
	}

	if len(nsNames) == 0 {
		return nil, fmt.Errorf("no NS records found for %s", zone)
	}

	glue := map[string][]string{}

	for _, rr := range r.Extra {
		switch g := rr.(type) {
		case *dns.A:
			name := strings.ToLower(g.Hdr.Name)
			glue[name] = append(glue[name], g.A.String())
		case *dns.AAAA:
			name := strings.ToLower(g.Hdr.Name)
			glue[name] = append(glue[name], g.AAAA.String())
		}
	}

	var ips []string

	var unglued []string

	for _, ns := range nsNames {
		if g, ok := glue[strings.ToLower(ns)]; ok {
			ips = append(ips, g...)
		} else {
			unglued = append(unglued, ns)
		}
	}

	ips = append(ips, w.lookupAll(ctx, unglued)...)

	addrs := nameserverAddrs(ips)
	if len(addrs) == 0 {
		return nil, fmt.Errorf("could not resolve IP for any NS of %s", zone)
	}

	return addrs, nil
}

// lookupAll resolves nameserver names that came without glue. The lookups
// run in parallel and share one time budget, so a slow lookup cannot use
// up the time left for the chain walk.
func (w *chainWalker) lookupAll(ctx context.Context, names []string) []string {
	if len(names) == 0 {
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, w.lookupTimeout)
	defer cancel()

	results := make([][]string, len(names))

	var wg sync.WaitGroup

	for i, name := range names {
		wg.Go(func() {
			if ips, err := w.lookupHost(ctx, name); err == nil {
				results[i] = ips
			}
		})
	}

	wg.Wait()

	var ips []string

	for _, r := range results {
		ips = append(ips, r...)
	}

	return ips
}

// nameserverAddrs turns IPs into unique IP:53 addresses, IPv4 first.
func nameserverAddrs(ips []string) []string {
	var v4, v6 []string

	seen := map[string]bool{}

	for _, ip := range ips {
		addr := net.JoinHostPort(ip, "53")
		if seen[addr] {
			continue
		}

		seen[addr] = true

		if net.ParseIP(ip).To4() != nil {
			v4 = append(v4, addr)
		} else {
			v6 = append(v6, addr)
		}
	}

	return append(v4, v6...)
}

// queryDS asks servers for the DS records of zone. It returns the records
// and the address of the server that answered.
func (w *chainWalker) queryDS(ctx context.Context, zone string, servers []string) ([]*dns.DS, string, error) {
	m := new(dns.Msg)
	m.SetQuestion(dns.Fqdn(zone), dns.TypeDS)
	m.RecursionDesired = false
	m.SetEdns0(edns0BufSize, true)

	r, server, err := w.exchangeAny(ctx, m, servers)
	if err != nil {
		return nil, "", err
	}

	var records []*dns.DS

	for _, rr := range r.Answer {
		if ds, ok := rr.(*dns.DS); ok {
			records = append(records, ds)
		}
	}

	return records, server, nil
}

// exchangeAny sends m to each server in turn and returns the first good
// reply together with the server that sent it. A single unreachable or
// failing server must not break the chain check while its siblings work.
// Servers that failed earlier in the walk are tried last.
func (w *chainWalker) exchangeAny(ctx context.Context, m *dns.Msg, servers []string) (*dns.Msg, string, error) {
	if len(servers) == 0 {
		return nil, "", errors.New("no servers to query")
	}

	var lastErr error

	for _, server := range w.failedLast(servers) {
		if err := ctx.Err(); err != nil {
			if lastErr == nil {
				lastErr = err
			}

			break
		}

		r, err := exchangeWithContext(ctx, m, server, w.ex)
		if err == nil {
			delete(w.failed, server)

			return r, server, nil
		}

		w.failed[server] = true
		lastErr = fmt.Errorf("%s: %w", server, err)
	}

	if len(servers) == 1 {
		return nil, "", lastErr
	}

	return nil, "", fmt.Errorf("no answer from %d servers, last error: %w", len(servers), lastErr)
}

func (w *chainWalker) failedLast(servers []string) []string {
	ordered := make([]string, 0, len(servers))

	var failed []string

	for _, s := range servers {
		if w.failed[s] {
			failed = append(failed, s)
		} else {
			ordered = append(ordered, s)
		}
	}

	return append(ordered, failed...)
}

// exchangeWithContext performs a DNS exchange with a per-call deadline derived
// from ctx, falling back to chainTimeout if ctx has no deadline.
func exchangeWithContext(ctx context.Context, m *dns.Msg, server string, ex exchanger) (*dns.Msg, error) {
	// Respect the context deadline: if it is tighter than chainTimeout, set
	// a shorter timeout on a fresh client rather than mutating the shared one.
	if dl, ok := ctx.Deadline(); ok {
		if remaining := time.Until(dl); remaining < chainTimeout {
			ex = &realExchanger{c: &dns.Client{Timeout: remaining}}
		}
	}

	r, _, err := ex.Exchange(m, server)
	if err != nil {
		return nil, err
	}

	if r.Rcode != dns.RcodeSuccess && r.Rcode != dns.RcodeNameError {
		return nil, fmt.Errorf("DNS error: %s", dns.RcodeToString[r.Rcode])
	}

	return r, nil
}
