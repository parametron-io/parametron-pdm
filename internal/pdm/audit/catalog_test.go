package audit

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func TestEveryAuditActionHasGroupAndFixedDetails(t *testing.T) {
	validGroups := map[string]bool{GroupUsers: true, GroupProjects: true, GroupServer: true}
	actionNamePattern := regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z0-9_]+)+$`)
	actionPrefixes := []string{
		"auth.", "project.", "repo.", "job.", "issue.", "pr.", "workflow.",
		"record_package.", "webhook_endpoint.", "notification.", "runner.",
		"server.", "setup.", "backup.", "restore.", "policy.",
	}
	falsePositives := map[string]bool{
		"server.yaml":      true,
		"notification.key": true,
	}
	for action, group := range actionGroups {
		if !validGroups[group] {
			t.Fatalf("action %q has invalid group %q", action, group)
		}
		if _, ok := actionDetailKeys[action]; !ok {
			t.Fatalf("action %q has no fixed detail key list", action)
		}
	}
	for action := range actionDetailKeys {
		if ActionGroup(action) == "" {
			t.Fatalf("detail key list exists for unknown action %q", action)
		}
	}
	reversePrefix := func(value string, prefixes []string) bool {
		for _, prefix := range prefixes {
			if strings.HasPrefix(value, prefix) {
				return true
			}
		}
		return false
	}
	repoRoot := filepath.Join("..", "..", "..")
	dynamicSuffixPattern := regexp.MustCompile(`eventPrefix\s*\+\s*"\.([a-z0-9_]+)"`)
	err := filepath.Walk(repoRoot, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if info.IsDir() {
			if info.Name() == ".git" || info.Name() == "vendor" || info.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		source, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, source, 0)
		if err != nil {
			return err
		}
		ast.Inspect(file, func(node ast.Node) bool {
			lit, ok := node.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			value, err := strconv.Unquote(lit.Value)
			if err != nil {
				return true
			}
			if !reversePrefix(value, actionPrefixes) || !actionNamePattern.MatchString(value) || falsePositives[value] {
				return true
			}
			if ActionGroup(value) == "" {
				t.Errorf("audit action %q in %s has no activity group", value, path)
			}
			if _, ok := actionDetailKeys[value]; !ok {
				t.Errorf("audit action %q in %s has no fixed details allowlist", value, path)
			}
			return true
		})
		for _, match := range dynamicSuffixPattern.FindAllSubmatch(source, -1) {
			suffix := string(match[1])
			for _, prefix := range []string{"issue.", "pr."} {
				action := prefix + suffix
				if ActionGroup(action) == "" {
					t.Errorf("dynamic audit action %q derived in %s has no activity group", action, path)
				}
				if _, ok := actionDetailKeys[action]; !ok {
					t.Errorf("dynamic audit action %q derived in %s has no details allowlist", action, path)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("scan audit actions: %v", err)
	}
}

func TestFilterActivityDetailsAllowlistAndUnknownAction(t *testing.T) {
	raw := json.RawMessage(`{
		"userId": 7, "username": "alice", "changes": {"visibility": {"old": "private", "new": "internal"}},
		"token": "prm_secret", "ipAddress": "10.0.0.5", "webhookUrl": "https://hook.example/secret",
		"content": "file body", "password": "hunter2"
	}`)
	details := FilterActivityDetails("server.settings_updated", raw)
	if details["userId"] != float64(7) || details["username"] != "alice" {
		t.Fatalf("server.settings_updated details = %+v", details)
	}
	if _, ok := details["changes"]; !ok || len(details) != 3 {
		t.Fatalf("server.settings_updated details keys = %+v, want userId/username/changes only", details)
	}
	for _, forbidden := range []string{"token", "ipAddress", "webhookUrl", "content", "password"} {
		if _, ok := details[forbidden]; ok {
			t.Fatalf("forbidden detail key %q leaked: %+v", forbidden, details)
		}
	}
	unknown := FilterActivityDetails("custom.unknown_action", raw)
	if unknown == nil || len(unknown) != 0 {
		t.Fatalf("unknown action details = %+v, want empty object", unknown)
	}
	roleDetails := FilterActivityDetails("auth.user_updated", json.RawMessage(`{"userId": 3, "username": "bob", "oldRole": "member", "role": "manager", "oldRoleExtra": "x"}`))
	if roleDetails["oldRole"] != "member" || roleDetails["role"] != "manager" {
		t.Fatalf("auth.user_updated role details = %+v", roleDetails)
	}
	if _, leaked := roleDetails["oldRoleExtra"]; leaked {
		t.Fatalf("non-allowlisted auth.user_updated key leaked: %+v", roleDetails)
	}
	if ActionGroup("server.settings_updated") != GroupServer ||
		ActionGroup("server.logo_updated") != GroupServer ||
		ActionGroup("server.logo_deleted") != GroupServer {
		t.Fatalf("server settings/logo actions must be in server group: %q %q %q",
			ActionGroup("server.settings_updated"), ActionGroup("server.logo_updated"), ActionGroup("server.logo_deleted"))
	}
}
