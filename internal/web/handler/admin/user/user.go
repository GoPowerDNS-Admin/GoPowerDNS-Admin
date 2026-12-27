// Package user provides handlers for managing users (CRUD) in admin area.
package user

import (
	"errors"
	"fmt"
	"strconv"

	"github.com/go-playground/validator/v10"
	"github.com/gofiber/fiber/v3"
	"github.com/rs/zerolog/log"
	"gorm.io/gorm"

	"github.com/GoPowerDNS-Admin/GoPowerDNS-Admin/internal/auth"
	"github.com/GoPowerDNS-Admin/GoPowerDNS-Admin/internal/config"
	"github.com/GoPowerDNS-Admin/GoPowerDNS-Admin/internal/db/models"
	"github.com/GoPowerDNS-Admin/GoPowerDNS-Admin/internal/web/handler"
	"github.com/GoPowerDNS-Admin/GoPowerDNS-Admin/internal/web/handler/dashboard"
	"github.com/GoPowerDNS-Admin/GoPowerDNS-Admin/internal/web/navigation"
	"github.com/GoPowerDNS-Admin/GoPowerDNS-Admin/internal/web/session"
)

const (
	// Path is the base path for user management.
	Path = handler.RootPath + "admin/user"

	// TemplateList is the template for listing users.
	TemplateList = "admin/user/list"
	// TemplateForm is the template for creating/updating a user.
	TemplateForm = "admin/user/form"

	// DefaultPageSize for pagination.
	DefaultPageSize = 25

	// adminUsername is the reserved admin account username.
	adminUsername = "admin"
)

// Service provides CRUD operations for users.
type Service struct {
	handler.Service
	cfg       *config.Config
	db        *gorm.DB
	validator *validator.Validate
}

// Handler is the exported instance.
var Handler = Service{}

// Init registers routes.
func (s *Service) Init(app *fiber.App, cfg *config.Config, db *gorm.DB, authService *auth.Service) {
	if app == nil || cfg == nil || db == nil {
		log.Fatal().Msg(handler.ErrNilACDFatalLogMsg)
		return
	}

	s.db = db
	s.cfg = cfg
	s.validator = validator.New()

	// Routes
	app.Get(Path, auth.RequirePermission(authService, auth.PermAdminUsers), s.List)
	app.Get(Path+"/new", auth.RequirePermission(authService, auth.PermAdminUsers), s.New)
	app.Post(Path, auth.RequirePermission(authService, auth.PermAdminUsers), s.Create)
	app.Get(Path+"/:id/edit", auth.RequirePermission(authService, auth.PermAdminUsers), s.Edit)
	app.Post(Path+"/:id", auth.RequirePermission(authService, auth.PermAdminUsers), s.Update)
	app.Post(Path+"/:id/delete", auth.RequirePermission(authService, auth.PermAdminUsers), s.Delete)
	app.Post(Path+"/:id/disable-totp", auth.RequirePermission(authService, auth.PermAdminUsers), s.DisableTOTP)
}

// listViewData and formViewData were initially planned as typed data holders, but this project uses
// fiber.Map with handler.BaseLayout for rendering, mirroring existing handlers (e.g., Groups).

// List shows users with simple pagination and search.
func (s *Service) List(c fiber.Ctx) error {
	nav := navigation.NewContext("Users", "admin", "user").
		AddBreadcrumb("Home", dashboard.Path, false).
		AddBreadcrumb("Admin", "#", false).
		AddBreadcrumb("Users", Path, true)

	page := fiber.Query[int](c, "page", 1)
	if page < 1 {
		page = 1
	}

	pageSize := fiber.Query[int](c, "pageSize", DefaultPageSize)
	if pageSize < 1 || pageSize > 100 {
		pageSize = DefaultPageSize
	}

	search := c.Query("search", "")

	var (
		users      []models.User
		totalCount int64
		tx         = s.db.Model(&models.User{})
	)

	if search != "" {
		like := "%" + search + "%"
		tx = tx.Where(
			"LOWER(username) LIKE LOWER(?) OR LOWER(email) LIKE LOWER(?) OR "+
				"LOWER(external_id) LIKE LOWER(?) OR LOWER(display_name) LIKE LOWER(?)",
			like,
			like,
			like,
			like,
		)
	}

	if err := tx.Count(&totalCount).Error; err != nil {
		log.Error().Err(err).Msg("count users failed")

		return c.Status(fiber.StatusInternalServerError).Render(TemplateList, fiber.Map{
			"Navigation": nav,
			"Error":      "Failed to load users",
			"Search":     search,
		}, handler.BaseLayout)
	}

	totalPages := int((totalCount + int64(pageSize) - 1) / int64(pageSize))
	if totalPages == 0 {
		totalPages = 1
	}

	if page > totalPages {
		page = totalPages
	}

	offset := (page - 1) * pageSize
	if err := tx.Preload("Role").Order("id DESC").Limit(pageSize).Offset(offset).Find(&users).Error; err != nil {
		log.Error().Err(err).Msg("query users failed")

		return c.Status(fiber.StatusInternalServerError).Render(TemplateList, fiber.Map{
			"Navigation": nav,
			"Error":      "Failed to load users",
			"Search":     search,
		}, handler.BaseLayout)
	}

	groupRoles := loadGroupRoles(s.db, users)

	// Get current user ID from the session
	var currentUserID uint64

	if sessionID := c.Cookies("session"); sessionID != "" {
		sessionData := new(session.Data)
		if err := sessionData.Read(sessionID); err == nil {
			currentUserID = sessionData.User.ID
		}
	}

	return c.Render(TemplateList, fiber.Map{
		"Navigation":    nav,
		"Users":         users,
		"GroupRoles":    groupRoles,
		"CurrentUserID": currentUserID,
		"Search":        search,
		"Page":          page,
		"PageSize":      pageSize,
		"TotalItems":    totalCount,
		"TotalPages":    totalPages,
		"HasPrev":       page > 1,
		"HasNext":       page < totalPages,
		"PrevPage":      page - 1,
		"NextPage":      page + 1,
	}, handler.BaseLayout)
}

// New shows the creation form.
func (s *Service) New(c fiber.Ctx) error {
	nav := navigation.NewContext("New User", "admin", "user").
		AddBreadcrumb("Home", dashboard.Path, false).
		AddBreadcrumb("Admin", "#", false).
		AddBreadcrumb("Users", Path, false).
		AddBreadcrumb("New", Path+"/new", true)

	var roles []models.Role
	if err := s.db.Order(handler.OrderNameASC).Find(&roles).Error; err != nil {
		log.Error().Err(err).Msg("failed to load roles")

		return c.Status(fiber.StatusInternalServerError).Render(TemplateForm, fiber.Map{
			"Navigation": nav,
			"Error":      "Failed to load roles",
		}, handler.BaseLayout)
	}

	var allTags []models.Tag
	s.db.Order("name asc").Find(&allTags)

	return c.Render(TemplateForm, fiber.Map{
		"Navigation":  nav,
		"User":        models.User{AuthSource: models.AuthSourceLocal, Active: true},
		"IsCreate":    true,
		"Roles":       roles,
		"AllTags":     allTags,
		"AssignedSet": map[uint]bool{},
	}, handler.BaseLayout)
}

// Create creates a new user.
func (s *Service) Create(c fiber.Ctx) error {
	var in struct {
		Username     string `form:"username"      validate:"required,min=3,max=100"`
		Email        string `form:"email"         validate:"required,email,max=255"`
		DisplayName  string `form:"displayname"   validate:"max=255"`
		AuthSource   string `form:"source"        validate:"required,oneof=local oidc ldap"`
		ExternalID   string `form:"external_id"`
		Password     string `form:"password"`
		Active       bool   `form:"active"`
		RoleID       uint   `form:"role_id"`
		TOTPRequired bool   `form:"totp_required"`
	}

	if err := c.Bind().Body(&in); err != nil {
		nav := navigation.NewContext("Users", "admin", "user").
			AddBreadcrumb("Home", dashboard.Path, false).
			AddBreadcrumb("Admin", "#", false).
			AddBreadcrumb("Users", Path, true)

		return c.Status(fiber.StatusBadRequest).Render(TemplateList, fiber.Map{
			"Navigation": nav,
			"Error":      "Invalid form data",
		}, handler.BaseLayout)
	}

	if in.AuthSource != "local" {
		in.Password = "" // ignore for non-local
	} else {
		in.ExternalID = "" // unused for local auth
	}

	if err := s.validator.Struct(in); err != nil {
		nav := navigation.NewContext("Users", "admin", "user").
			AddBreadcrumb("Home", dashboard.Path, false).
			AddBreadcrumb("Admin", "#", false).
			AddBreadcrumb("Users", Path, true)

		return c.Status(fiber.StatusBadRequest).Render(TemplateList, fiber.Map{
			"Navigation": nav,
			"Error":      "Please correct the highlighted errors",
		}, handler.BaseLayout)
	}

	user := models.User{
		Username:     in.Username,
		Email:        in.Email,
		DisplayName:  in.DisplayName,
		AuthSource:   models.AuthSource(in.AuthSource),
		ExternalID:   in.ExternalID,
		Active:       in.Active,
		RoleID:       in.RoleID,
		TOTPRequired: in.TOTPRequired,
	}
	if user.RoleID == 0 {
		var userRole models.Role
		if err := s.db.Where(models.WhereNameIs, "user").First(&userRole).Error; err == nil && userRole.ID != 0 {
			user.RoleID = userRole.ID
		}
	}

	if in.AuthSource == string(models.AuthSourceLocal) && in.Password != "" {
		user.Password = models.HashPassword(in.Password)
	}

	if err := s.db.Create(&user).Error; err != nil {
		// Unique constraint errors etc.
		nav := navigation.NewContext("Users", "admin", "user").
			AddBreadcrumb("Home", dashboard.Path, false).
			AddBreadcrumb("Admin", "#", false).
			AddBreadcrumb("Users", Path, true)

		return c.Status(fiber.StatusBadRequest).Render(TemplateList, fiber.Map{
			"Navigation": nav,
			"Error":      "Failed to create user: " + err.Error(),
		}, handler.BaseLayout)
	}

	syncUserTags(s.db, user.ID, parseUintIDs(c, "tag_ids"))

	return c.Redirect().To(Path)
}

// Edit shows the edit form for a user.
func (s *Service) Edit(c fiber.Ctx) error {
	id, err := strconv.Atoi(c.Params("id"))
	if err != nil || id <= 0 {
		return c.Redirect().To(Path)
	}

	var user models.User
	if err := s.db.First(&user, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return c.Redirect().To(Path)
		}

		return c.Status(fiber.StatusInternalServerError).Render(TemplateForm, fiber.Map{
			"Error": "Failed to load user",
		}, handler.BaseLayout)
	}

	var roles []models.Role
	if err := s.db.Order(handler.OrderNameASC).Find(&roles).Error; err != nil {
		log.Error().Err(err).Msg("failed to load roles")

		return c.Status(fiber.StatusInternalServerError).Render(TemplateForm, fiber.Map{
			"Error": "Failed to load roles",
		}, handler.BaseLayout)
	}

	nav := navigation.NewContext("Edit User", "admin", "user").
		AddBreadcrumb("Home", dashboard.Path, false).
		AddBreadcrumb("Admin", "#", false).
		AddBreadcrumb("Users", Path, false).
		AddBreadcrumb("Edit", Path+"/"+strconv.Itoa(id)+"/edit", true)

	var allTags []models.Tag
	s.db.Order("name asc").Find(&allTags)

	var assignedTags []models.UserTag
	s.db.Where("user_id = ?", user.ID).Find(&assignedTags)

	assignedSet := make(map[uint]bool, len(assignedTags))
	for i := range assignedTags {
		assignedSet[assignedTags[i].TagID] = true
	}

	return c.Render(TemplateForm, fiber.Map{
		"Navigation":      nav,
		"User":            user,
		"IsCreate":        false,
		"Roles":           roles,
		"AllTags":         allTags,
		"AssignedSet":     assignedSet,
		"DemoAdminLocked": s.cfg.Demo && user.Username == adminUsername,
	}, handler.BaseLayout)
}

// Update updates a user.
func (s *Service) Update(c fiber.Ctx) error {
	id, err := strconv.Atoi(c.Params("id"))
	if err != nil || id <= 0 {
		return c.Redirect().To(Path)
	}

	var in struct {
		Username     string `form:"username"      validate:"required,min=3,max=100"`
		Email        string `form:"email"         validate:"required,email,max=255"`
		DisplayName  string `form:"displayname"   validate:"max=255"`
		AuthSource   string `form:"source"        validate:"required,oneof=local oidc ldap"`
		Password     string `form:"password"`
		Active       bool   `form:"active"`
		RoleID       uint   `form:"role_id"`
		TOTPRequired bool   `form:"totp_required"`
	}
	if err = c.Bind().Body(&in); err != nil {
		return c.Status(fiber.StatusBadRequest).Render(TemplateForm, fiber.Map{
			"Error": "Invalid form data",
		}, handler.BaseLayout)
	}

	if in.AuthSource != "local" {
		in.Password = ""
	}

	if err = s.validator.Struct(in); err != nil {
		return c.Status(fiber.StatusBadRequest).Render(TemplateForm, fiber.Map{
			"Error": "Please correct the highlighted errors",
		}, handler.BaseLayout)
	}

	var user models.User
	if err = s.db.First(&user, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return c.Redirect().To(Path)
		}

		return c.Status(fiber.StatusInternalServerError).Render(TemplateForm, fiber.Map{
			"Error": "Failed to load user",
		}, handler.BaseLayout)
	}

	// Load roles for error re-renders.
	var roles []models.Role
	if err = s.db.Order(handler.OrderNameASC).Find(&roles).Error; err != nil {
		log.Error().Err(err).Msg("failed to load roles for update render")
	}

	editNav := navigation.NewContext("Edit User", "admin", "user").
		AddBreadcrumb("Home", dashboard.Path, false).
		AddBreadcrumb("Admin", "#", false).
		AddBreadcrumb("Users", Path, false).
		AddBreadcrumb("Edit", Path+"/"+strconv.Itoa(id)+"/edit", true)

	renderUpdateErr := func(msg string) error {
		return c.Status(fiber.StatusBadRequest).Render(TemplateForm, fiber.Map{
			"Navigation": editNav,
			"Error":      msg,
			"User":       user,
			"IsCreate":   false,
			"Roles":      roles,
		}, handler.BaseLayout)
	}

	if s.cfg.Demo && user.Username == adminUsername {
		return c.Status(fiber.StatusForbidden).Render(TemplateForm, fiber.Map{
			"Navigation":      editNav,
			"User":            user,
			"IsCreate":        false,
			"Roles":           roles,
			"DemoAdminLocked": true,
		}, handler.BaseLayout)
	}

	if isLastActiveAdmin(s.db, &user, in.RoleID, in.Active) {
		return renderUpdateErr("Cannot demote or deactivate the last active admin user")
	}

	if isSelfDeactivation(c, id, in.Active) {
		return renderUpdateErr("You cannot deactivate your own account")
	}

	user.Username = in.Username
	user.Email = in.Email
	user.DisplayName = in.DisplayName
	user.AuthSource = models.AuthSource(in.AuthSource)
	user.Active = in.Active
	user.RoleID = in.RoleID
	user.TOTPRequired = in.TOTPRequired

	if in.AuthSource == string(models.AuthSourceLocal) && in.Password != "" {
		user.Password = models.HashPassword(in.Password)
	}

	if err = s.db.Save(&user).Error; err != nil {
		return c.Status(fiber.StatusBadRequest).Render(TemplateForm, fiber.Map{
			"Error": "Failed to update user: " + err.Error(),
		}, handler.BaseLayout)
	}

	syncUserTags(s.db, user.ID, parseUintIDs(c, "tag_ids"))

	return c.Redirect().To(Path + "/" + strconv.Itoa(id) + "/edit")
}

// isLastActiveAdmin reports whether the proposed update would remove the last active admin.
func isLastActiveAdmin(db *gorm.DB, user *models.User, newRoleID uint, newActive bool) bool {
	var adminRole models.Role
	if err := db.Where(models.WhereNameIs, "admin").First(&adminRole).Error; err != nil || adminRole.ID == 0 {
		return false
	}

	if user.RoleID != adminRole.ID {
		return false
	}

	if newRoleID == adminRole.ID && newActive {
		return false
	}

	var otherActiveAdmins int64
	db.Model(&models.User{}).
		Where("role_id = ? AND active = ? AND id != ?", adminRole.ID, true, user.ID).
		Count(&otherActiveAdmins)

	return otherActiveAdmins == 0
}

// isSelfDeactivation reports whether the current session user is deactivating their own account.
func isSelfDeactivation(c fiber.Ctx, id int, newActive bool) bool {
	if newActive {
		return false
	}

	sessionID := c.Cookies("session")
	if sessionID == "" {
		return false
	}

	current := new(session.Data)
	if err := current.Read(sessionID); err != nil {
		return false
	}

	if id <= 0 {
		return false
	}

	return current.User.ID == uint64(id)
}

// Delete removes a user.
func (s *Service) Delete(c fiber.Ctx) error {
	id, err := strconv.Atoi(c.Params("id"))
	if err != nil || id <= 0 {
		return c.Redirect().To(Path)
	}

	// Load the user to check if they can be deleted
	var user models.User
	if err := s.db.Preload("Role").First(&user, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return c.Redirect().To(Path)
		}

		nav := navigation.NewContext("Users", "admin", "user").
			AddBreadcrumb("Home", dashboard.Path, false).
			AddBreadcrumb("Admin", "#", false).
			AddBreadcrumb("Users", Path, true)

		return c.Status(fiber.StatusInternalServerError).Render(TemplateList, fiber.Map{
			"Navigation": nav,
			"Error":      "Failed to load user.",
		}, handler.BaseLayout)
	}

	// Prevent deleting admin users, whether the admin role is assigned directly
	// or inherited via a group mapping (mirrors the disabled Delete button in the UI).
	inheritedAdmin, errRole := hasGroupRole(s.db, user.ID, "admin")
	if errRole != nil {
		// Fail closed: if the inherited-admin check cannot be verified, refuse the
		// deletion rather than risk removing a privileged account on a query failure.
		return c.Status(fiber.StatusInternalServerError).Render(TemplateList, fiber.Map{
			"Navigation": usersListNav(),
			"Error":      "Could not verify user permissions; deletion aborted.",
		}, handler.BaseLayout)
	}

	if user.Role.Name == "admin" || inheritedAdmin {
		return c.Status(fiber.StatusForbidden).Render(TemplateList, fiber.Map{
			"Navigation": usersListNav(),
			"Error":      "Cannot delete admin users.",
		}, handler.BaseLayout)
	}

	// Prevent a user (including admin) from deleting themselves
	// Read current session and compare target id with logged-in user id
	if sessionID := c.Cookies("session"); sessionID != "" {
		current := new(session.Data)
		if errSess := current.Read(sessionID); errSess == nil {
			if current.User.ID == uint64(id) {
				nav := navigation.NewContext("Users", "admin", "user").
					AddBreadcrumb("Home", dashboard.Path, false).
					AddBreadcrumb("Admin", "#", false).
					AddBreadcrumb("Users", Path, true)

				return c.Status(fiber.StatusBadRequest).Render(TemplateList, fiber.Map{
					"Navigation": nav,
					"Error":      "You cannot delete your own account.",
				}, handler.BaseLayout)
			}
		}
	}

	if err := s.db.Delete(&models.User{}, id).Error; err != nil {
		nav := navigation.NewContext("Users", "admin", "user").
			AddBreadcrumb("Home", dashboard.Path, false).
			AddBreadcrumb("Admin", "#", false).
			AddBreadcrumb("Users", Path, true)

		return c.Status(fiber.StatusBadRequest).Render(TemplateList, fiber.Map{
			"Navigation": nav,
			"Error":      "Failed to delete user: " + err.Error(),
		}, handler.BaseLayout)
	}

	return c.Redirect().To(Path)
}

// DisableTOTP clears TOTP for a local user, provided TOTP was not admin-enforced.
func (s *Service) DisableTOTP(c fiber.Ctx) error {
	id, err := strconv.Atoi(c.Params("id"))
	if err != nil || id <= 0 {
		return c.Redirect().To(Path)
	}

	var user models.User
	if err = s.db.First(&user, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return c.Redirect().To(Path)
		}

		return c.Status(fiber.StatusInternalServerError).Redirect().To(Path)
	}

	editPath := Path + "/" + strconv.Itoa(id) + "/edit"

	if user.AuthSource != models.AuthSourceLocal {
		return c.Redirect().To(editPath)
	}

	if !user.TOTPEnabled {
		return c.Redirect().To(editPath)
	}

	if user.TOTPRequired {
		return c.Status(fiber.StatusForbidden).Redirect().To(editPath)
	}

	if err = s.db.Model(&user).Updates(map[string]any{
		"totp_enabled": false,
		"totp_secret":  "",
	}).Error; err != nil {
		log.Error().Err(err).Uint64("user_id", user.ID).Msg("failed to disable TOTP")
	}

	return c.Redirect().To(editPath)
}

// parseUintIDs reads a multi-value form field and returns a slice of uint values.
func parseUintIDs(c fiber.Ctx, field string) []uint {
	vals := c.Request().PostArgs().PeekMulti(field)

	result := make([]uint, 0, len(vals))
	for _, v := range vals {
		n := 0
		ok := true

		for _, b := range v {
			if b < '0' || b > '9' {
				ok = false
				break
			}

			n = n*10 + int(b-'0')
		}

		if ok && n > 0 {
			result = append(result, uint(n))
		}
	}

	return result
}

// syncUserTags replaces the UserTag entries for the given user with the provided tag IDs.
func syncUserTags(db *gorm.DB, userID uint64, tagIDs []uint) {
	db.Where("user_id = ?", userID).Delete(&models.UserTag{})

	for _, tagID := range tagIDs {
		db.Create(&models.UserTag{UserID: userID, TagID: tagID})
	}
}

// userGroupRole is a projection used by loadGroupRoles to map a user ID to a role name
// inherited via group membership.
type userGroupRole struct {
	UserID   uint64
	RoleName string
}

// loadGroupRoles returns a map of user ID → distinct role names inherited via group mappings.
// Only roles that differ from the user's direct role are included, so the template only
// shows a badge when there is genuinely additional access to communicate.
func loadGroupRoles(db *gorm.DB, users []models.User) map[uint64][]string {
	if len(users) == 0 {
		return nil
	}

	userIDs := make([]uint64, len(users))
	directRoleByUserID := make(map[uint64]string, len(users))

	for i := range users {
		userIDs[i] = users[i].ID
		directRoleByUserID[users[i].ID] = users[i].Role.Name
	}

	var rows []userGroupRole

	err := db.Table("roles").
		Select("user_groups.user_id AS user_id, roles.name AS role_name").
		Joins("JOIN group_mappings ON group_mappings.role_id = roles.id").
		Joins("JOIN user_groups ON user_groups.group_id = group_mappings.group_id").
		Where("user_groups.user_id IN ?", userIDs).
		Order("roles.name ASC").
		Scan(&rows).Error
	if err != nil {
		log.Error().Err(err).Msg("failed to load group roles for user list")
		return nil
	}

	result := make(map[uint64][]string)

	for _, row := range rows {
		if row.RoleName == directRoleByUserID[row.UserID] {
			continue
		}

		seen := result[row.UserID]
		duplicate := false

		for _, existing := range seen {
			if existing == row.RoleName {
				duplicate = true
				break
			}
		}

		if !duplicate {
			result[row.UserID] = append(result[row.UserID], row.RoleName)
		}
	}

	return result
}

// usersListNav builds the breadcrumb/navigation context for the users list page.
func usersListNav() *navigation.Context {
	return navigation.NewContext("Users", "admin", "user").
		AddBreadcrumb("Home", dashboard.Path, false).
		AddBreadcrumb("Admin", "#", false).
		AddBreadcrumb("Users", Path, true)
}

// hasGroupRole reports whether the user inherits the named role via any group mapping.
// The error must be handled by the caller: for security guards, treat an error as
// "cannot verify" and fail closed rather than assuming the role is absent.
func hasGroupRole(db *gorm.DB, userID uint64, roleName string) (bool, error) {
	var count int64

	err := db.Table("roles").
		Joins("JOIN group_mappings ON group_mappings.role_id = roles.id").
		Joins("JOIN user_groups ON user_groups.group_id = group_mappings.group_id").
		Where("user_groups.user_id = ? AND roles.name = ?", userID, roleName).
		Count(&count).Error
	if err != nil {
		log.Error().Err(err).Uint64("user_id", userID).Str("role", roleName).
			Msg("failed to check group role")

		return false, fmt.Errorf("check group role: %w", err)
	}

	return count > 0, nil
}
