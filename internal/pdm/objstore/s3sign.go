package objstore

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	emptyPayloadSHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	s3Algorithm        = "AWS4-HMAC-SHA256"
	s3Service          = "s3"
	s3Terminator       = "aws4_request"
)

func sha256HexBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(data))
	return mac.Sum(nil)
}

func deriveSigningKey(secret, shortDate, region, service string) []byte {
	dateKey := hmacSHA256([]byte("AWS4"+secret), shortDate)
	regionKey := hmacSHA256(dateKey, region)
	serviceKey := hmacSHA256(regionKey, service)
	return hmacSHA256(serviceKey, s3Terminator)
}

func awsURIEncode(value string, encodeSlash bool) string {
	var b strings.Builder
	for _, char := range []byte(value) {
		if (char >= 'A' && char <= 'Z') || (char >= 'a' && char <= 'z') || (char >= '0' && char <= '9') ||
			char == '-' || char == '_' || char == '.' || char == '~' || (!encodeSlash && char == '/') {
			b.WriteByte(char)
			continue
		}
		fmt.Fprintf(&b, "%%%02X", char)
	}
	return b.String()
}

func canonicalQueryString(query map[string]string) string {
	if len(query) == 0 {
		return ""
	}
	keys := make([]string, 0, len(query))
	for key := range query {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, awsURIEncode(key, true)+"="+awsURIEncode(query[key], true))
	}
	return strings.Join(parts, "&")
}

func canonicalQueryFromURL(u *url.URL) string {
	values := u.Query()
	query := map[string]string{}
	for key, list := range values {
		if len(list) > 0 {
			query[key] = list[0]
		}
	}
	return canonicalQueryString(query)
}

func (s *S3) scope(shortDate string) string {
	return shortDate + "/" + s.cfg.Region + "/" + s3Service + "/" + s3Terminator
}

func (s *S3) signRequest(req *http.Request, payloadHash string) {
	now := s.clock().UTC()
	amzDate := now.Format("20060102T150405Z")
	shortDate := now.Format("20060102")
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	headerNames := []string{"host", "x-amz-content-sha256", "x-amz-date"}
	headerValues := map[string]string{
		"host":                 req.URL.Host,
		"x-amz-content-sha256": payloadHash,
		"x-amz-date":           amzDate,
	}
	if s.cfg.SessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", s.cfg.SessionToken)
		headerNames = append(headerNames, "x-amz-security-token")
		headerValues["x-amz-security-token"] = s.cfg.SessionToken
	}
	sort.Strings(headerNames)
	var canonicalHeaders strings.Builder
	for _, name := range headerNames {
		canonicalHeaders.WriteString(name)
		canonicalHeaders.WriteString(":")
		canonicalHeaders.WriteString(strings.TrimSpace(headerValues[name]))
		canonicalHeaders.WriteString("\n")
	}
	signedHeaders := strings.Join(headerNames, ";")
	canonicalRequest := strings.Join([]string{
		req.Method,
		req.URL.EscapedPath(),
		canonicalQueryFromURL(req.URL),
		canonicalHeaders.String(),
		signedHeaders,
		payloadHash,
	}, "\n")
	scope := s.scope(shortDate)
	stringToSign := strings.Join([]string{
		s3Algorithm, amzDate, scope, sha256HexBytes([]byte(canonicalRequest)),
	}, "\n")
	signature := hex.EncodeToString(hmacSHA256(deriveSigningKey(s.cfg.SecretAccessKey, shortDate, s.cfg.Region, s3Service), stringToSign))
	authorization := fmt.Sprintf("%s Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		s3Algorithm, s.cfg.AccessKeyID, scope, signedHeaders, signature)
	req.Header.Set("Authorization", authorization)
}

func (s *S3) presignObjectURL(method, digest string, at time.Time, ttl time.Duration) (string, time.Time, error) {
	if method != http.MethodGet && method != http.MethodPut {
		return "", time.Time{}, fmt.Errorf("%w: unsupported presign method", ErrBackendFailure)
	}
	if err := s.validateDigest(digest); err != nil {
		return "", time.Time{}, err
	}
	seconds := int64(ttl / time.Second)
	if seconds <= 0 {
		return "", time.Time{}, fmt.Errorf("%w: presign ttl must be at least one second", ErrBackendFailure)
	}
	if ttl > 7*24*time.Hour {
		return "", time.Time{}, fmt.Errorf("%w: presign ttl exceeds seven days", ErrBackendFailure)
	}
	if at.IsZero() {
		at = s.clock()
	}
	at = at.UTC()
	amzDate := at.Format("20060102T150405Z")
	shortDate := at.Format("20060102")
	scope := s.scope(shortDate)
	query := map[string]string{
		"X-Amz-Algorithm":     s3Algorithm,
		"X-Amz-Credential":    s.cfg.AccessKeyID + "/" + scope,
		"X-Amz-Date":          amzDate,
		"X-Amz-Expires":       strconv.FormatInt(seconds, 10),
		"X-Amz-SignedHeaders": "host",
	}
	if s.cfg.SessionToken != "" {
		query["X-Amz-Security-Token"] = s.cfg.SessionToken
	}
	canonicalQuery := canonicalQueryString(query)
	u := s.objectURL(digest)
	canonicalRequest := strings.Join([]string{
		method,
		u.EscapedPath(),
		canonicalQuery,
		"host:" + u.Host + "\n",
		"host",
		"UNSIGNED-PAYLOAD",
	}, "\n")
	stringToSign := strings.Join([]string{
		s3Algorithm, amzDate, scope, sha256HexBytes([]byte(canonicalRequest)),
	}, "\n")
	signature := hex.EncodeToString(hmacSHA256(deriveSigningKey(s.cfg.SecretAccessKey, shortDate, s.cfg.Region, s3Service), stringToSign))
	urlText := u.String() + "?" + canonicalQuery + "&X-Amz-Signature=" + signature
	return urlText, at.Add(ttl), nil
}

var _ URLSigner = (*S3Presigner)(nil)

// S3Presigner implements URLSigner with S3 SigV4 query-string presigned URLs.
type S3Presigner struct {
	store *S3
	ttl   time.Duration
}

// NewS3Presigner builds a presigner bound to an S3 adapter. A non-positive ttl
// uses the store's configured PresignTTL.
func NewS3Presigner(store *S3, ttl time.Duration) *S3Presigner {
	if ttl <= 0 && store != nil {
		ttl = store.cfg.PresignTTL
	}
	return &S3Presigner{store: store, ttl: ttl}
}

// PresignedURL returns a direct S3-compatible presigned PUT/GET URL and its
// expiry. The URL is deterministic for a fixed clock, method, digest, and ttl.
func (p *S3Presigner) PresignedURL(method, digest string, at time.Time) (string, time.Time, error) {
	if p == nil || p.store == nil {
		return "", time.Time{}, fmt.Errorf("%w: s3 presigner is not configured", ErrBackendFailure)
	}
	ttl := p.ttl
	if ttl <= 0 {
		ttl = p.store.cfg.PresignTTL
	}
	return p.store.presignObjectURL(strings.ToUpper(method), digest, at, ttl)
}

func sortInfos(objects []Info) {
	sort.Slice(objects, func(i, j int) bool { return objects[i].SHA256 < objects[j].SHA256 })
}

func decodeS3XML(reader io.Reader, destination any) error {
	decoder := xml.NewDecoder(io.LimitReader(reader, 8<<20))
	return decoder.Decode(destination)
}

func parseS3ErrorXML(body []byte) (string, string) {
	var payload struct {
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	}
	if err := xml.NewDecoder(bytes.NewReader(body)).Decode(&payload); err != nil {
		return "", ""
	}
	return payload.Code, payload.Message
}
