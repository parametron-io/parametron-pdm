package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/serverconfig"
	"parametron/internal/pdm/service"
)

type adminCompanyJSON struct {
	Name     string `json:"name"`
	TimeZone string `json:"time_zone"`
}

type adminProjectDefaultsJSON struct {
	Approvals       int    `json:"approvals"`
	StorageLimitGB  *int64 `json:"storage_limit_gb"`
	MaxRepositories *int64 `json:"max_repositories"`
	Visibility      string `json:"visibility"`
	AskAgain        bool   `json:"ask_again"`
}

type adminUserDefaultsJSON struct {
	Role                    string `json:"role"`
	MaxProjects             *int64 `json:"max_projects"`
	MinPasswordLength       int    `json:"min_password_length"`
	SessionHours            int    `json:"session_hours"`
	ChangeTemporaryPassword bool   `json:"change_temporary_password"`
}

type adminRepositoryDefaultsJSON struct {
	Visibility         string `json:"visibility"`
	MainBranch         string `json:"main_branch"`
	MaxFileMB          *int64 `json:"max_file_mb"`
	DeleteMergedBranch bool   `json:"delete_merged_branch"`
}

type adminDefaultsJSON struct {
	Project    adminProjectDefaultsJSON    `json:"project"`
	User       adminUserDefaultsJSON       `json:"user"`
	Repository adminRepositoryDefaultsJSON `json:"repository"`
}

type adminSettingsJSON struct {
	Version  int               `json:"version"`
	Company  *adminCompanyJSON `json:"company"`
	Defaults adminDefaultsJSON `json:"defaults"`
}

type adminSettingsResponse struct {
	Revision *string           `json:"revision"`
	Settings adminSettingsJSON `json:"settings"`
	HasLogo  bool              `json:"has_logo"`
	Text     string            `json:"text"`
}

func copyLimitPointer(limit serverconfig.Limit) *int64 {
	if limit.Value == nil {
		return nil
	}
	value := *limit.Value
	return &value
}

func adminSettingsResponseFromView(view service.ServerSettingsView) adminSettingsResponse {
	settings := view.Settings
	askAgain := serverconfig.DefaultAskAgain
	if settings.Defaults.Project.AskAgain != nil {
		askAgain = *settings.Defaults.Project.AskAgain
	}
	minPasswordLength := serverconfig.DefaultMinPasswordLength
	if settings.Defaults.User.MinPasswordLength != nil {
		minPasswordLength = *settings.Defaults.User.MinPasswordLength
	}
	sessionHours := serverconfig.DefaultSessionHours
	if settings.Defaults.User.SessionHours != nil {
		sessionHours = *settings.Defaults.User.SessionHours
	}
	visibility := settings.Defaults.Project.Visibility
	if visibility == "" {
		visibility = serverconfig.DefaultVisibility
	}
	role := settings.Defaults.User.Role
	if role == "" {
		role = serverconfig.DefaultUserRole
	}
	changeTemporaryPassword := serverconfig.DefaultChangeTemporaryPassword
	if settings.Defaults.User.ChangeTemporaryPassword != nil {
		changeTemporaryPassword = *settings.Defaults.User.ChangeTemporaryPassword
	}
	repoVisibility := settings.Defaults.Repository.Visibility
	if repoVisibility == "" {
		repoVisibility = serverconfig.DefaultRepositoryVisibility
	}
	mainBranch := settings.Defaults.Repository.MainBranch
	if mainBranch == "" {
		mainBranch = serverconfig.DefaultMainBranch
	}
	deleteMergedBranch := serverconfig.DefaultDeleteMergedBranch
	if settings.Defaults.Repository.DeleteMergedBranch != nil {
		deleteMergedBranch = *settings.Defaults.Repository.DeleteMergedBranch
	}
	var company *adminCompanyJSON
	if settings.Company != nil {
		company = &adminCompanyJSON{Name: settings.Company.Name, TimeZone: settings.Company.TimeZone}
	}
	revision := (*string)(nil)
	if view.Revision != nil {
		value := *view.Revision
		revision = &value
	}
	return adminSettingsResponse{
		Revision: revision,
		Settings: adminSettingsJSON{
			Version: serverconfig.CurrentVersion,
			Company: company,
			Defaults: adminDefaultsJSON{
				Project: adminProjectDefaultsJSON{
					Approvals:       settings.Defaults.Project.Approvals,
					StorageLimitGB:  copyLimitPointer(settings.Defaults.Project.StorageLimitGB),
					MaxRepositories: copyLimitPointer(settings.Defaults.Project.MaxRepositories),
					Visibility:      string(visibility),
					AskAgain:        askAgain,
				},
				User: adminUserDefaultsJSON{
					Role:                    string(role),
					MaxProjects:             copyLimitPointer(settings.Defaults.User.MaxProjects),
					MinPasswordLength:       minPasswordLength,
					SessionHours:            sessionHours,
					ChangeTemporaryPassword: changeTemporaryPassword,
				},
				Repository: adminRepositoryDefaultsJSON{
					Visibility:         repoVisibility,
					MainBranch:         mainBranch,
					MaxFileMB:          copyLimitPointer(settings.Defaults.Repository.MaxFileMB),
					DeleteMergedBranch: deleteMergedBranch,
				},
			},
		},
		HasLogo: view.HasLogo,
		Text:    view.Text,
	}
}

type putAdminSettingsRequest struct {
	Revision json.RawMessage `json:"revision"`
	Settings json.RawMessage `json:"settings"`
}

type putAdminLogoRequest struct {
	Revision   json.RawMessage `json:"revision"`
	LogoBase64 string          `json:"logo_base64"`
}

func parseRevisionRaw(raw json.RawMessage) (*string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil, nil
	}
	if trimmed[0] != '"' {
		return nil, model.NewError("invalid_request", "revision must be a string or null")
	}
	var revision string
	if err := json.Unmarshal(trimmed, &revision); err != nil {
		return nil, model.NewError("invalid_request", "revision must be a string or null")
	}
	return &revision, nil
}

func (h *Handler) getAdminSettings(w http.ResponseWriter, r *http.Request) {
	if !requestActor(r).IsInstanceAdmin {
		writeServiceError(w, model.ErrForbidden)
		return
	}
	view, err := h.service.GetAdminSettings(r.Context(), requestActor(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, adminSettingsResponseFromView(view))
}

func (h *Handler) putAdminSettings(w http.ResponseWriter, r *http.Request) {
	if !requestActor(r).IsInstanceAdmin {
		writeServiceError(w, model.ErrForbidden)
		return
	}
	var req putAdminSettingsRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if len(bytes.TrimSpace(req.Settings)) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "settings is required")
		return
	}
	revision, err := parseRevisionRaw(req.Revision)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	settings, err := parseAdminSettingsJSON(req.Settings)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	view, err := h.service.UpdateAdminSettings(r.Context(), requestActor(r), revision, settings, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, adminSettingsResponseFromView(view))
}

func (h *Handler) putAdminSettingsLogo(w http.ResponseWriter, r *http.Request) {
	if !requestActor(r).IsInstanceAdmin {
		writeServiceError(w, model.ErrForbidden)
		return
	}
	var req putAdminLogoRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	revision, err := parseRevisionRaw(req.Revision)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	view, err := h.service.UpdateAdminLogo(r.Context(), requestActor(r), revision, req.LogoBase64, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, adminSettingsResponseFromView(view))
}

func (h *Handler) deleteAdminSettingsLogo(w http.ResponseWriter, r *http.Request) {
	if !requestActor(r).IsInstanceAdmin {
		writeServiceError(w, model.ErrForbidden)
		return
	}
	query := r.URL.Query()
	for key := range query {
		if key != "revision" {
			writeError(w, http.StatusBadRequest, "invalid_request", "unknown admin settings query parameter: "+key)
			return
		}
	}
	var revision *string
	if value := query.Get("revision"); value != "" && value != "null" {
		copied := value
		revision = &copied
	}
	view, err := h.service.DeleteAdminLogo(r.Context(), requestActor(r), revision, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, adminSettingsResponseFromView(view))
}

func invalidSettings(field, reason string) error {
	return model.NewErrorWithDetails("invalid_settings", reason, map[string]any{
		"field": field, "reason": reason,
	})
}

func missingSetting(field string) error {
	return invalidSettings(field, "is required")
}

func requireJSONKey(object map[string]json.RawMessage, key, field string) (json.RawMessage, error) {
	raw, ok := object[key]
	if !ok {
		return nil, missingSetting(field)
	}
	return raw, nil
}

func joinField(prefix, key string) string {
	if prefix == "" {
		return key
	}
	return prefix + "." + key
}

func parseJSONObjectRaw(raw json.RawMessage, field string) (map[string]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, invalidSettings(field, "must be an object")
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &object); err != nil {
		return nil, invalidSettings(field, "must be an object")
	}
	return object, nil
}

func checkAllowedJSONKeys(object map[string]json.RawMessage, prefix string, allowed map[string]struct{}, special map[string]string) error {
	keys := make([]string, 0, len(object))
	for key := range object {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if reason, ok := special[key]; ok {
			return invalidSettings(joinField(prefix, key), reason)
		}
		if _, ok := allowed[key]; !ok {
			return invalidSettings(joinField(prefix, key), "unknown setting")
		}
	}
	return nil
}

func parseWholeIntText(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", errors.New("must be a whole number")
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return "", errors.New("must be a whole number")
	}
	number, ok := value.(json.Number)
	if !ok {
		return "", errors.New("must be a whole number")
	}
	text := number.String()
	if strings.ContainsAny(text, ".eE") {
		return "", errors.New("must be a whole number")
	}
	return text, nil
}

func parseWholeIntRaw(raw json.RawMessage) (int64, error) {
	text, err := parseWholeIntText(raw)
	if err != nil {
		return 0, err
	}
	parsed, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return 0, errors.New("must be a whole number")
	}
	return parsed, nil
}

func parseWholeIntValue(raw json.RawMessage) (int, error) {
	text, err := parseWholeIntText(raw)
	if err != nil {
		return 0, err
	}
	parsed, err := strconv.Atoi(text)
	if err != nil {
		return 0, errors.New("must be a whole number")
	}
	return parsed, nil
}

func parseStringRaw(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return "", errors.New("must be a string")
	}
	var value string
	if err := json.Unmarshal(trimmed, &value); err != nil {
		return "", errors.New("must be a string")
	}
	return value, nil
}

func parseBoolRaw(raw json.RawMessage) (bool, error) {
	trimmed := bytes.TrimSpace(raw)
	if string(trimmed) == "true" {
		return true, nil
	}
	if string(trimmed) == "false" {
		return false, nil
	}
	return false, errors.New("must be true or false")
}

func parseJSONLimitValue(raw json.RawMessage, field string) (serverconfig.Limit, error) {
	trimmed := bytes.TrimSpace(raw)
	if string(trimmed) == "null" {
		return serverconfig.Limit{Set: true, Value: nil}, nil
	}
	value, err := parseWholeIntRaw(raw)
	if err != nil {
		return serverconfig.Limit{}, invalidSettings(field, "must be a whole number or null")
	}
	return serverconfig.Limit{Set: true, Value: &value}, nil
}

func parseAdminSettingsJSON(raw json.RawMessage) (serverconfig.Settings, error) {
	root, err := parseJSONObjectRaw(raw, "settings")
	if err != nil {
		return serverconfig.Settings{}, err
	}
	if err := checkAllowedJSONKeys(root, "", map[string]struct{}{"version": {}, "company": {}, "defaults": {}}, nil); err != nil {
		return serverconfig.Settings{}, err
	}
	versionRaw, err := requireJSONKey(root, "version", "version")
	if err != nil {
		return serverconfig.Settings{}, err
	}
	if version, err := parseWholeIntRaw(versionRaw); err != nil || version != serverconfig.CurrentVersion {
		return serverconfig.Settings{}, invalidSettings("version", "version must be 1")
	}
	companyRaw, err := requireJSONKey(root, "company", "company")
	if err != nil {
		return serverconfig.Settings{}, err
	}
	var company *serverconfig.Company
	if string(bytes.TrimSpace(companyRaw)) != "null" {
		companyObject, err := parseJSONObjectRaw(companyRaw, "company")
		if err != nil {
			return serverconfig.Settings{}, err
		}
		if err := checkAllowedJSONKeys(companyObject, "company", map[string]struct{}{"name": {}, "time_zone": {}}, map[string]string{
			"logo": "logo is managed by the logo endpoint",
		}); err != nil {
			return serverconfig.Settings{}, err
		}
		nameRaw, err := requireJSONKey(companyObject, "name", "company.name")
		if err != nil {
			return serverconfig.Settings{}, err
		}
		timeZoneRaw, err := requireJSONKey(companyObject, "time_zone", "company.time_zone")
		if err != nil {
			return serverconfig.Settings{}, err
		}
		name, err := parseStringRaw(nameRaw)
		if err != nil {
			return serverconfig.Settings{}, invalidSettings("company.name", "must be a string")
		}
		timeZone, err := parseStringRaw(timeZoneRaw)
		if err != nil {
			return serverconfig.Settings{}, invalidSettings("company.time_zone", "must be a string")
		}
		company = &serverconfig.Company{Name: name, TimeZone: timeZone}
	}
	defaultsRaw, err := requireJSONKey(root, "defaults", "defaults")
	if err != nil {
		return serverconfig.Settings{}, err
	}
	defaultsObject, err := parseJSONObjectRaw(defaultsRaw, "defaults")
	if err != nil {
		return serverconfig.Settings{}, err
	}
	if err := checkAllowedJSONKeys(defaultsObject, "defaults", map[string]struct{}{"project": {}, "user": {}, "repository": {}}, nil); err != nil {
		return serverconfig.Settings{}, err
	}
	projectRaw, err := requireJSONKey(defaultsObject, "project", "defaults.project")
	if err != nil {
		return serverconfig.Settings{}, err
	}
	projectObject, err := parseJSONObjectRaw(projectRaw, "defaults.project")
	if err != nil {
		return serverconfig.Settings{}, err
	}
	if err := checkAllowedJSONKeys(projectObject, "defaults.project", map[string]struct{}{
		"approvals": {}, "storage_limit_gb": {}, "max_repositories": {}, "visibility": {}, "ask_again": {},
	}, nil); err != nil {
		return serverconfig.Settings{}, err
	}
	approvalsRaw, err := requireJSONKey(projectObject, "approvals", "defaults.project.approvals")
	if err != nil {
		return serverconfig.Settings{}, err
	}
	approvalsValue, err := parseWholeIntValue(approvalsRaw)
	if err != nil || approvalsValue < 0 || approvalsValue > 3 {
		return serverconfig.Settings{}, invalidSettings("defaults.project.approvals", "must be a whole number between 0 and 3")
	}
	storageLimitRaw, err := requireJSONKey(projectObject, "storage_limit_gb", "defaults.project.storage_limit_gb")
	if err != nil {
		return serverconfig.Settings{}, err
	}
	maxRepositoriesRaw, err := requireJSONKey(projectObject, "max_repositories", "defaults.project.max_repositories")
	if err != nil {
		return serverconfig.Settings{}, err
	}
	storageLimit, err := parseJSONLimitValue(storageLimitRaw, "defaults.project.storage_limit_gb")
	if err != nil {
		return serverconfig.Settings{}, err
	}
	maxRepositories, err := parseJSONLimitValue(maxRepositoriesRaw, "defaults.project.max_repositories")
	if err != nil {
		return serverconfig.Settings{}, err
	}
	visibilityRaw, err := requireJSONKey(projectObject, "visibility", "defaults.project.visibility")
	if err != nil {
		return serverconfig.Settings{}, err
	}
	visibilityValue, err := parseStringRaw(visibilityRaw)
	if err != nil {
		return serverconfig.Settings{}, invalidSettings("defaults.project.visibility", "must be a string")
	}
	if visibilityValue == "" {
		return serverconfig.Settings{}, invalidSettings("defaults.project.visibility", "must be private or internal")
	}
	visibility := model.Visibility(visibilityValue)
	askAgainRaw, err := requireJSONKey(projectObject, "ask_again", "defaults.project.ask_again")
	if err != nil {
		return serverconfig.Settings{}, err
	}
	askAgainValue, err := parseBoolRaw(askAgainRaw)
	if err != nil {
		return serverconfig.Settings{}, invalidSettings("defaults.project.ask_again", "must be true or false")
	}
	askAgain := &askAgainValue
	project := serverconfig.ProjectDefaults{
		Approvals:       approvalsValue,
		StorageLimitGB:  storageLimit,
		MaxRepositories: maxRepositories,
		Visibility:      visibility,
		AskAgain:        askAgain,
	}
	user := serverconfig.UserDefaults{}
	userRaw, err := requireJSONKey(defaultsObject, "user", "defaults.user")
	if err != nil {
		return serverconfig.Settings{}, err
	}
	userObject, err := parseJSONObjectRaw(userRaw, "defaults.user")
	if err != nil {
		return serverconfig.Settings{}, err
	}
	if err := checkAllowedJSONKeys(userObject, "defaults.user", map[string]struct{}{
		"role": {}, "max_projects": {}, "min_password_length": {}, "session_hours": {}, "change_temporary_password": {},
	}, nil); err != nil {
		return serverconfig.Settings{}, err
	}
	roleRaw, err := requireJSONKey(userObject, "role", "defaults.user.role")
	if err != nil {
		return serverconfig.Settings{}, err
	}
	roleValue, err := parseStringRaw(roleRaw)
	if err != nil {
		return serverconfig.Settings{}, invalidSettings("defaults.user.role", "must be a string")
	}
	if roleValue == "" {
		return serverconfig.Settings{}, invalidSettings("defaults.user.role", "must be member or manager")
	}
	user.Role = model.Role(roleValue)
	maxProjectsRaw, err := requireJSONKey(userObject, "max_projects", "defaults.user.max_projects")
	if err != nil {
		return serverconfig.Settings{}, err
	}
	maxProjects, err := parseJSONLimitValue(maxProjectsRaw, "defaults.user.max_projects")
	if err != nil {
		return serverconfig.Settings{}, err
	}
	user.MaxProjects = maxProjects
	minRaw, err := requireJSONKey(userObject, "min_password_length", "defaults.user.min_password_length")
	if err != nil {
		return serverconfig.Settings{}, err
	}
	minValue, err := parseWholeIntValue(minRaw)
	if err != nil || minValue < 8 || minValue > 64 {
		return serverconfig.Settings{}, invalidSettings("defaults.user.min_password_length", "must be a whole number between 8 and 64")
	}
	user.MinPasswordLength = &minValue
	sessionRaw, err := requireJSONKey(userObject, "session_hours", "defaults.user.session_hours")
	if err != nil {
		return serverconfig.Settings{}, err
	}
	sessionValue, err := parseWholeIntValue(sessionRaw)
	if err != nil || (sessionValue != 12 && sessionValue != 168 && sessionValue != 720) {
		return serverconfig.Settings{}, invalidSettings("defaults.user.session_hours", "must be a whole number (12, 168, or 720)")
	}
	user.SessionHours = &sessionValue
	changeTemporaryRaw, err := requireJSONKey(userObject, "change_temporary_password", "defaults.user.change_temporary_password")
	if err != nil {
		return serverconfig.Settings{}, err
	}
	changeTemporaryValue, err := parseBoolRaw(changeTemporaryRaw)
	if err != nil {
		return serverconfig.Settings{}, invalidSettings("defaults.user.change_temporary_password", "must be true or false")
	}
	user.ChangeTemporaryPassword = &changeTemporaryValue
	repository := serverconfig.RepositoryDefaults{}
	repositoryRaw, err := requireJSONKey(defaultsObject, "repository", "defaults.repository")
	if err != nil {
		return serverconfig.Settings{}, err
	}
	repositoryObject, err := parseJSONObjectRaw(repositoryRaw, "defaults.repository")
	if err != nil {
		return serverconfig.Settings{}, err
	}
	if err := checkAllowedJSONKeys(repositoryObject, "defaults.repository", map[string]struct{}{
		"visibility": {}, "main_branch": {}, "max_file_mb": {}, "delete_merged_branch": {},
	}, nil); err != nil {
		return serverconfig.Settings{}, err
	}
	repoVisibilityRaw, err := requireJSONKey(repositoryObject, "visibility", "defaults.repository.visibility")
	if err != nil {
		return serverconfig.Settings{}, err
	}
	repoVisibilityValue, err := parseStringRaw(repoVisibilityRaw)
	if err != nil {
		return serverconfig.Settings{}, invalidSettings("defaults.repository.visibility", "must be a string")
	}
	if repoVisibilityValue == "" {
		return serverconfig.Settings{}, invalidSettings("defaults.repository.visibility", "must be project or private")
	}
	repository.Visibility = repoVisibilityValue
	mainBranchRaw, err := requireJSONKey(repositoryObject, "main_branch", "defaults.repository.main_branch")
	if err != nil {
		return serverconfig.Settings{}, err
	}
	mainBranchValue, err := parseStringRaw(mainBranchRaw)
	if err != nil {
		return serverconfig.Settings{}, invalidSettings("defaults.repository.main_branch", "must be a string")
	}
	if err := model.ValidateBranchName(mainBranchValue); err != nil {
		return serverconfig.Settings{}, invalidSettings("defaults.repository.main_branch", "must be a valid branch name")
	}
	repository.MainBranch = mainBranchValue
	maxFileMBRaw, err := requireJSONKey(repositoryObject, "max_file_mb", "defaults.repository.max_file_mb")
	if err != nil {
		return serverconfig.Settings{}, err
	}
	maxFileMB, err := parseJSONLimitValue(maxFileMBRaw, "defaults.repository.max_file_mb")
	if err != nil {
		return serverconfig.Settings{}, err
	}
	repository.MaxFileMB = maxFileMB
	deleteMergedRaw, err := requireJSONKey(repositoryObject, "delete_merged_branch", "defaults.repository.delete_merged_branch")
	if err != nil {
		return serverconfig.Settings{}, err
	}
	deleteMergedValue, err := parseBoolRaw(deleteMergedRaw)
	if err != nil {
		return serverconfig.Settings{}, invalidSettings("defaults.repository.delete_merged_branch", "must be true or false")
	}
	repository.DeleteMergedBranch = &deleteMergedValue
	return serverconfig.Settings{
		Company: company,
		Defaults: serverconfig.Defaults{
			Project:    project,
			User:       user,
			Repository: repository,
		},
	}, nil
}
