package dnssec

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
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

// walkChain walks from the root down to zoneName, verifying that each
// delegation has a DS record published at the parent.
func walkChain(ctx context.Context, zoneName string, ex exchanger) ChainResult {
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

		link, nextServers := checkDelegation(ctx, child, parent, servers, ex)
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
func checkDelegation(ctx context.Context, child, parent string, servers []string, ex exchanger) (ChainLink, []string) {
	link := ChainLink{Zone: child}

	parentNS, err := findAuthNS(ctx, parent, servers, ex)
	if err != nil {
		link.Status = linkStatusError
		link.Detail = fmt.Sprintf("could not find authoritative NS for %s: %v", parent, err)

		return link, nil
	}

	ds, answeredBy, err := queryDS(ctx, child, parentNS, ex)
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
	childNS, _ := findAuthNS(ctx, child, parentNS, ex) //nolint:errcheck // non-fatal; caller falls back to parent servers

	return link, childNS
}

// findAuthNS asks servers for the NS records of zone and returns the
// addresses (IP:port) of every nameserver it can resolve.
func findAuthNS(ctx context.Context, zone string, servers []string, ex exchanger) ([]string, error) {
	m := new(dns.Msg)
	m.SetQuestion(dns.Fqdn(zone), dns.TypeNS)
	m.RecursionDesired = false

	r, _, err := exchangeAny(ctx, m, servers, ex)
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
		if a, ok := rr.(*dns.A); ok {
			name := strings.ToLower(a.Hdr.Name)
			glue[name] = append(glue[name], a.A.String())
		}
	}

	var addrs []string

	seen := map[string]bool{}

	for _, ns := range nsNames {
		ips, ok := glue[strings.ToLower(ns)]
		if !ok {
			ips, err = net.DefaultResolver.LookupHost(ctx, ns)
			if err != nil {
				continue
			}
		}

		for _, ip := range ips {
			addr := net.JoinHostPort(ip, "53")
			if !seen[addr] {
				seen[addr] = true
				addrs = append(addrs, addr)
			}
		}
	}

	if len(addrs) == 0 {
		return nil, fmt.Errorf("could not resolve IP for any NS of %s", zone)
	}

	return addrs, nil
}

// queryDS asks servers for the DS records of zone. It returns the records
// and the address of the server that answered.
func queryDS(ctx context.Context, zone string, servers []string, ex exchanger) ([]*dns.DS, string, error) {
	m := new(dns.Msg)
	m.SetQuestion(dns.Fqdn(zone), dns.TypeDS)
	m.RecursionDesired = false
	m.SetEdns0(edns0BufSize, true)

	r, server, err := exchangeAny(ctx, m, servers, ex)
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
func exchangeAny(ctx context.Context, m *dns.Msg, servers []string, ex exchanger) (*dns.Msg, string, error) {
	if len(servers) == 0 {
		return nil, "", errors.New("no servers to query")
	}

	var lastErr error

	for _, server := range servers {
		if err := ctx.Err(); err != nil {
			if lastErr == nil {
				lastErr = err
			}

			break
		}

		r, err := exchangeWithContext(ctx, m, server, ex)
		if err == nil {
			return r, server, nil
		}

		lastErr = fmt.Errorf("%s: %w", server, err)
	}

	if len(servers) == 1 {
		return nil, "", lastErr
	}

	return nil, "", fmt.Errorf("no answer from %d servers, last error: %w", len(servers), lastErr)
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
