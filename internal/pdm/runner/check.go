package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"
	"unicode/utf8"

	"parametron/internal/pdm/model"
)

// Version is the runner version reported during registration (overridable at build time).
var Version = "dev"

const (
	defaultFreeCADBin        = "parametron-freecad"
	defaultFreeCADTimeout    = 60 * time.Second
	defaultStorageCheckLimit = 15 * time.Second
	defaultFailedHBInterval  = 5 * time.Second
	defaultFailedCheckRetry  = 1 * time.Minute
)

type selfCheckResult struct {
	Check      *model.RunnerCheck
	CADVersion string
	LogMessage string
}

func buildCleanEnvironment(homeDir, tmpDir string) []string {
	pathValue := os.Getenv("PATH")
	if strings.TrimSpace(pathValue) == "" {
		pathValue = "/usr/local/bin:/usr/bin:/bin"
	}
	langValue := os.Getenv("LANG")
	if strings.TrimSpace(langValue) == "" {
		langValue = "C.UTF-8"
	}
	env := []string{
		"PATH=" + pathValue,
		"HOME=" + homeDir,
		"TMPDIR=" + tmpDir,
		"LANG=" + langValue,
	}
	return env
}

func buildEngineEnvironment(homeDir, tmpDir string) []string {
	env := buildCleanEnvironment(homeDir, tmpDir)
	for _, key := range []string{"PARAMETRON_FREECAD_RUNTIME", "PARAMETRON_FREECAD_BIN"} {
		if value := strings.TrimSpace(os.Getenv(key)); value != "" {
			env = append(env, key+"="+value)
		}
	}
	return env
}

func truncateDetail(s string) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) <= model.MaxRunnerCheckDetailChars {
		return s
	}
	runes := []rune(s)
	return string(runes[:model.MaxRunnerCheckDetailChars])
}

func checkStorageOrigin(ctx context.Context, httpClient *http.Client, storageOrigin string) (bool, string, error) {
	if httpClient == nil {
		httpClient = &http.Client{}
	}
	checkClient := *httpClient
	checkClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}
	checkCtx, cancel := context.WithTimeout(ctx, defaultStorageCheckLimit)
	defer cancel()
	req, err := http.NewRequestWithContext(checkCtx, http.MethodHead, storageOrigin, nil)
	if err != nil {
		return false, formatStorageUnreachable(storageOrigin), err
	}
	resp, err := checkClient.Do(req)
	if err != nil {
		if host, ok := nameNotFoundHost(err, storageOrigin); ok {
			return false, formatNameNotFound(host), err
		}
		if isCertError(err) {
			return false, formatUntrustedCert(storageOrigin), err
		}
		return false, formatStorageUnreachable(storageOrigin), err
	}
	_ = resp.Body.Close()
	return true, "", nil
}

func parseFreeCADVersion(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	var asString string
	if err := json.Unmarshal(trimmed, &asString); err == nil {
		return strings.TrimSpace(asString)
	}
	var asSlice []string
	if err := json.Unmarshal(trimmed, &asSlice); err == nil && len(asSlice) > 0 {
		if len(asSlice) >= 3 {
			return strings.Join(asSlice[:3], ".")
		}
		return strings.Join(asSlice, ".")
	}
	return ""
}

func checkFreeCADSmoke(ctx context.Context, bin string, timeout time.Duration, jobUser *jobUser) (cadVersion string, detail string, err error) {
	if strings.TrimSpace(bin) == "" {
		bin = defaultFreeCADBin
	}
	if timeout <= 0 {
		timeout = defaultFreeCADTimeout
	}
	tmpDir, mkErr := os.MkdirTemp("", "parametron-check-*")
	if mkErr != nil {
		return "", "failed to create temp directory for FreeCAD check", mkErr
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()
	if jobUser != nil {
		_ = os.Chmod(tmpDir, 0o750)
		_ = chownTree(tmpDir, jobUser)
	}

	checkCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.Command(bin, "smoke")
	cmd.Env = buildEngineEnvironment(tmpDir, tmpDir)
	prepareProcessGroupForUser(cmd, jobUser)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if startErr := cmd.Start(); startErr != nil {
		return "", fmt.Sprintf("failed to run %s smoke: %v", bin, startErr), startErr
	}
	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()
	var waitErr error
	select {
	case waitErr = <-waitCh:
	case <-checkCtx.Done():
		killProcessGroup(cmd)
		<-waitCh
		if checkCtx.Err() == context.DeadlineExceeded {
			return "", fmt.Sprintf("%s smoke timed out", bin), checkCtx.Err()
		}
		return "", "FreeCAD check canceled", checkCtx.Err()
	}
	if waitErr != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = waitErr.Error()
		}
		return "", fmt.Sprintf("%s smoke failed: %s", bin, msg), waitErr
	}
	var payload struct {
		Status         string          `json:"status"`
		FreeCADVersion json.RawMessage `json:"freecadVersion"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &payload); err != nil {
		return "", fmt.Sprintf("%s smoke returned invalid JSON", bin), err
	}
	if payload.Status != "ok" {
		return "", fmt.Sprintf("%s smoke returned status %q", bin, payload.Status), fmt.Errorf("status %q", payload.Status)
	}
	return parseFreeCADVersion(payload.FreeCADVersion), "", nil
}

func runSelfCheck(ctx context.Context, httpClient *http.Client, storageOrigin *string, freeCADBin string, freeCADTimeout time.Duration, jobUser *jobUser) selfCheckResult {
	if storageOrigin != nil && strings.TrimSpace(*storageOrigin) != "" {
		ok, logMsg, err := checkStorageOrigin(ctx, httpClient, strings.TrimSpace(*storageOrigin))
		if !ok {
			return selfCheckResult{
				Check: &model.RunnerCheck{
					Status: model.RunnerCheckFailed,
					Code:   model.RunnerCheckCodeStorageUnreachable,
					Detail: truncateDetail(err.Error()),
				},
				LogMessage: logMsg,
			}
		}
	}
	cadVersion, detail, err := checkFreeCADSmoke(ctx, freeCADBin, freeCADTimeout, jobUser)
	if err != nil {
		return selfCheckResult{
			Check: &model.RunnerCheck{
				Status: model.RunnerCheckFailed,
				Code:   model.RunnerCheckCodeFreeCADFailed,
				Detail: truncateDetail(detail),
			},
			LogMessage: truncateDetail(detail),
		}
	}
	return selfCheckResult{
		Check: &model.RunnerCheck{
			Status: model.RunnerCheckPassed,
		},
		CADVersion: cadVersion,
	}
}
