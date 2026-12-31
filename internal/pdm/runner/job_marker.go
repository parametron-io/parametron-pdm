package runner

import (
	"crypto/rand"
	"encoding/hex"
)

const jobMarkerEnvKey = "PARAMETRON_JOB_MARKER"

func newJobMarker() (string, error) {
	buffer := make([]byte, 16)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	return hex.EncodeToString(buffer), nil
}

func appendJobMarker(env []string, marker string) []string {
	if marker == "" {
		return env
	}
	return append(env, jobMarkerEnvKey+"="+marker)
}
