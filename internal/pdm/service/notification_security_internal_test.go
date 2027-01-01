package service

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func failureCodeOf(t *testing.T, err error) string {
	t.Helper()
	if err == nil {
		t.Fatal("expected error")
	}
	code := deliveryFailureCode(err)
	if code == "" {
		t.Fatalf("error %v has no deterministic classification", err)
	}
	return code
}

func TestWebhookURLPolicyValidationDefaultsAndOverrides(t *testing.T) {
	defaultPolicy := defaultNotificationDeliveryPolicy()
	allowLocal := NotificationDeliveryPolicy{WebhookAllowHTTP: true, WebhookAllowPrivateTargets: true}
	cases := []struct {
		name   string
		raw    string
		policy NotificationDeliveryPolicy
		ok     bool
		code   string
	}{
		{"public https", "https://hooks.example.test/notify", defaultPolicy, true, ""},
		{"http default denied", "http://hooks.example.test/notify", defaultPolicy, false, "webhook_scheme_not_allowed"},
		{"http allowed", "http://hooks.example.test/notify", NotificationDeliveryPolicy{WebhookAllowHTTP: true}, true, ""},
		{"ftp denied", "ftp://hooks.example.test/notify", defaultPolicy, false, "webhook_scheme_not_allowed"},
		{"userinfo denied", "https://user:pass@hooks.example.test/notify", defaultPolicy, false, "webhook_url_invalid"},
		{"fragment denied", "https://hooks.example.test/notify#frag", defaultPolicy, false, "webhook_url_invalid"},
		{"relative denied", "/relative/path", defaultPolicy, false, "webhook_url_invalid"},
		{"localhost denied", "https://localhost/notify", defaultPolicy, false, "webhook_target_denied"},
		{"localhost subdomain denied", "https://api.localhost/notify", defaultPolicy, false, "webhook_target_denied"},
		{"loopback v4 denied", "https://127.0.0.1/notify", defaultPolicy, false, "webhook_target_denied"},
		{"loopback mapped v6 denied", "https://[::ffff:127.0.0.1]/notify", defaultPolicy, false, "webhook_target_denied"},
		{"loopback v6 denied", "https://[::1]/notify", defaultPolicy, false, "webhook_target_denied"},
		{"private 10 denied", "https://10.1.2.3/notify", defaultPolicy, false, "webhook_target_denied"},
		{"private 172 denied", "https://172.16.5.4/notify", defaultPolicy, false, "webhook_target_denied"},
		{"private 192 denied", "https://192.168.1.10/notify", defaultPolicy, false, "webhook_target_denied"},
		{"link local denied", "https://169.254.1.2/notify", defaultPolicy, false, "webhook_target_denied"},
		{"metadata ip denied", "https://169.254.169.254/latest/meta-data", defaultPolicy, false, "webhook_target_denied"},
		{"metadata ip denied even private allowed", "https://169.254.169.254/latest/meta-data", allowLocal, false, "webhook_target_denied"},
		{"metadata ecs denied even private allowed", "https://169.254.170.2/v2/credentials", allowLocal, false, "webhook_target_denied"},
		{"metadata host denied", "https://metadata.google.internal/computeMetadata/v1", allowLocal, false, "webhook_target_denied"},
		{"metadata azure denied", "https://metadata.azure.internal/metadata", allowLocal, false, "webhook_target_denied"},
		{"unspecified denied even private allowed", "https://0.0.0.0/notify", allowLocal, false, "webhook_target_denied"},
		{"cgnat denied", "https://100.64.0.1/notify", defaultPolicy, false, "webhook_target_denied"},
		{"loopback allowed override", "https://127.0.0.1/notify", NotificationDeliveryPolicy{WebhookAllowPrivateTargets: true}, true, ""},
		{"private allowed override", "https://192.168.1.10/notify", NotificationDeliveryPolicy{WebhookAllowPrivateTargets: true}, true, ""},
		{"link local allowed override", "https://169.254.1.2/notify", NotificationDeliveryPolicy{WebhookAllowPrivateTargets: true}, true, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := validateWebhookURLPolicy(tc.raw, tc.policy)
			if tc.ok {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if code := failureCodeOf(t, err); code != tc.code {
				t.Fatalf("code = %q, want %q (err=%v)", code, tc.code, err)
			}
		})
	}
}

func TestWebhookTransportSSRFDNSRedirectTimeoutAndTLSClassification(t *testing.T) {
	deliver := func(request WebhookDeliveryRequest) (int, error) {
		return httpWebhookTransport{}.Deliver(context.Background(), request)
	}
	// Local fake server works only when private/http targets are explicitly allowed.
	var mu sync.Mutex
	paths := map[string]int{}
	var receivedHeaders http.Header
	var receivedBody string
	finalServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths[r.URL.Path]++
		mu.Unlock()
		switch r.URL.Path {
		case "/hook":
			body := make([]byte, r.ContentLength)
			_, _ = r.Body.Read(body)
			mu.Lock()
			receivedHeaders = r.Header.Clone()
			receivedBody = string(body)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case "/redirect":
			http.Redirect(w, r, "/final", http.StatusFound)
		case "/final":
			w.WriteHeader(http.StatusNoContent)
		case "/loop1":
			http.Redirect(w, r, "/loop2", http.StatusFound)
		case "/loop2":
			http.Redirect(w, r, "/final", http.StatusFound)
		case "/silent":
			time.Sleep(120 * time.Millisecond)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer finalServer.Close()

	request := WebhookDeliveryRequest{
		URL: finalServer.URL + "/hook", Body: []byte("payload"), Timeout: 2 * time.Second,
		Headers:   map[string]string{"X-Parametron-Event": "issue.opened"},
		AllowHTTP: false, AllowPrivateTargets: false,
	}
	if code := failureCodeOf(t, func() error { _, err := deliver(request); return err }()); code != "webhook_target_denied" && code != "webhook_scheme_not_allowed" {
		t.Fatalf("default local target code = %q", code)
	}
	mu.Lock()
	if paths["/hook"] != 0 {
		t.Fatalf("blocked target received request")
	}
	mu.Unlock()
	request.AllowHTTP = true
	request.AllowPrivateTargets = true
	status, err := deliver(request)
	if err != nil || status != http.StatusNoContent {
		t.Fatalf("allowed local delivery status=%d err=%v", status, err)
	}
	mu.Lock()
	if paths["/hook"] != 1 || receivedHeaders.Get("X-Parametron-Event") != "issue.opened" || receivedBody != "payload" {
		t.Fatalf("delivered request counts=%v headers=%v body=%q", paths, receivedHeaders, receivedBody)
	}
	mu.Unlock()

	// Redirects are denied by default and bounded when explicitly allowed.
	redirectRequest := request
	redirectRequest.URL = finalServer.URL + "/redirect"
	redirectRequest.MaxRedirects = 0
	if code := failureCodeOf(t, func() error { _, err := deliver(redirectRequest); return err }()); code != "webhook_redirect_denied" {
		t.Fatalf("redirect denied code = %q", code)
	}
	mu.Lock()
	finalCount := paths["/final"]
	mu.Unlock()
	redirectRequest.MaxRedirects = 1
	if status, err := deliver(redirectRequest); err != nil || status != http.StatusNoContent {
		t.Fatalf("allowed redirect status=%d err=%v", status, err)
	}
	mu.Lock()
	if paths["/final"] != finalCount+1 {
		t.Fatalf("allowed redirect did not reach final")
	}
	mu.Unlock()
	redirectRequest.URL = finalServer.URL + "/loop1"
	redirectRequest.MaxRedirects = 1
	if code := failureCodeOf(t, func() error { _, err := deliver(redirectRequest); return err }()); code != "webhook_redirect_limit" {
		t.Fatalf("redirect limit code = %q", code)
	}
	redirectRequest.URL = finalServer.URL + "/redirect"
	redirectRequest.MaxRedirects = 2
	// Redirect to metadata host is rejected even when redirects are allowed.
	metaRedirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://metadata.google.internal/latest/meta-data", http.StatusFound)
	}))
	defer metaRedirect.Close()
	redirectRequest.URL = metaRedirect.URL
	redirectRequest.MaxRedirects = 2
	if code := failureCodeOf(t, func() error { _, err := deliver(redirectRequest); return err }()); code != "webhook_target_denied" {
		t.Fatalf("metadata redirect code = %q", code)
	}

	// Timeout classification.
	timeoutRequest := request
	timeoutRequest.URL = finalServer.URL + "/silent"
	timeoutRequest.Timeout = 25 * time.Millisecond
	if code := failureCodeOf(t, func() error { _, err := deliver(timeoutRequest); return err }()); code != "webhook_timeout" {
		t.Fatalf("timeout code = %q", code)
	}

	// DNS failure classification.
	dnsRequest := NotificationDeliveryPolicy{WebhookMaxRedirects: 0}
	dnsURL := "https://does-not-exist.parametron.invalid/hook"
	if _, err := validateWebhookURLPolicy(dnsURL, dnsRequest); err != nil {
		t.Fatalf("synthetic DNS hostname should pass static policy: %v", err)
	}
	if code := failureCodeOf(t, func() error {
		_, err := httpWebhookTransport{}.Deliver(context.Background(), WebhookDeliveryRequest{
			URL: dnsURL, Body: []byte("{}"), Timeout: 2 * time.Second,
		})
		return err
	}()); code != "webhook_dns_failed" {
		t.Fatalf("DNS failure code = %q", code)
	}

	// TLS verification failure classification for a self-signed target.
	tlsServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer tlsServer.Close()
	tlsRequest := WebhookDeliveryRequest{
		URL: tlsServer.URL + "/hook", Body: []byte("{}"), Timeout: 2 * time.Second,
		AllowHTTP: false, AllowPrivateTargets: true,
	}
	if code := failureCodeOf(t, func() error { _, err := deliver(tlsRequest); return err }()); code != "webhook_tls_failed" {
		t.Fatalf("self-signed TLS code = %q", code)
	}
}

func TestConfigureNotificationDeliveryPolicyAndCAFile(t *testing.T) {
	svc := &Service{}
	if err := svc.ConfigureNotificationDelivery(NotificationDeliveryPolicy{WebhookMaxRedirects: -1}); err == nil {
		t.Fatal("expected negative redirect policy error")
	}
	if err := svc.ConfigureNotificationDelivery(NotificationDeliveryPolicy{WebhookMaxRedirects: 6}); err == nil {
		t.Fatal("expected redirect upper bound error")
	}
	if err := svc.ConfigureNotificationDelivery(NotificationDeliveryPolicy{SMTPTimeout: -time.Second}); err == nil {
		t.Fatal("expected negative SMTP timeout error")
	}
	if err := svc.ConfigureNotificationDelivery(NotificationDeliveryPolicy{SMTPCAFile: filepath.Join(t.TempDir(), "missing.pem")}); err == nil {
		t.Fatal("expected missing CA file error")
	}
	badPath := filepath.Join(t.TempDir(), "bad.pem")
	if err := os.WriteFile(badPath, []byte("not a certificate"), 0o600); err != nil {
		t.Fatalf("write bad CA: %v", err)
	}
	if err := svc.ConfigureNotificationDelivery(NotificationDeliveryPolicy{SMTPCAFile: badPath}); err == nil {
		t.Fatal("expected invalid CA PEM error")
	}
	_, certPEM, _ := generateSMTPTestCertificate(t)
	caPath := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caPath, certPEM, 0o600); err != nil {
		t.Fatalf("write CA: %v", err)
	}
	if err := svc.ConfigureNotificationDelivery(NotificationDeliveryPolicy{
		WebhookAllowHTTP: true, WebhookAllowPrivateTargets: true, WebhookMaxRedirects: 2,
		SMTPAllowInsecure: true, SMTPCAFile: caPath, SMTPTimeout: 3 * time.Second,
	}); err != nil {
		t.Fatalf("ConfigureNotificationDelivery valid: %v", err)
	}
	if svc.smtpRootCAs == nil || svc.notificationPolicy.WebhookMaxRedirects != 2 || svc.notificationPolicy.SMTPTimeout != 3*time.Second {
		t.Fatalf("policy not applied: %+v rootCAs=%v", svc.notificationPolicy, svc.smtpRootCAs != nil)
	}
}

type fakeSMTPConfig struct {
	cert        tls.Certificate
	certPEM     []byte
	port        int
	startTLS    bool
	silent      bool
	rejectAuth  bool
	authMessage string
	listener    net.Listener
	mu          sync.Mutex
	messages    []string
	cmdLines    []string
	closeOnce   sync.Once
}

func generateSMTPTestCertificate(t *testing.T) (tls.Certificate, []byte, string) {
	t.Helper()
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &privateKey.PublicKey, privateKey)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(privateKey)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatalf("key pair: %v", err)
	}
	return cert, certPEM, string(keyPEM)
}

func startFakeSMTP(t *testing.T, startTLS, silent bool) *fakeSMTPConfig {
	t.Helper()
	cert, certPEM, _ := generateSMTPTestCertificate(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen SMTP: %v", err)
	}
	cfg := &fakeSMTPConfig{
		cert: cert, certPEM: certPEM, port: listener.Addr().(*net.TCPAddr).Port,
		startTLS: startTLS, silent: silent, listener: listener,
	}
	t.Cleanup(cfg.Close)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go cfg.handle(conn)
		}
	}()
	return cfg
}

func (f *fakeSMTPConfig) Close() {
	f.closeOnce.Do(func() { _ = f.listener.Close() })
}

func (f *fakeSMTPConfig) handle(conn net.Conn) {
	defer conn.Close()
	if f.silent {
		time.Sleep(300 * time.Millisecond)
		return
	}
	_, _ = fmt.Fprintf(conn, "220 localhost ESMTP\r\n")
	reader := bufio.NewReader(conn)
	tlsActive := false
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.TrimSpace(line)
		upper := strings.ToUpper(cmd)
		f.mu.Lock()
		f.cmdLines = append(f.cmdLines, cmd)
		f.mu.Unlock()
		switch {
		case strings.HasPrefix(upper, "EHLO"):
			if f.startTLS && !tlsActive {
				_, _ = fmt.Fprintf(conn, "250-localhost\r\n250-STARTTLS\r\n250 AUTH PLAIN\r\n")
			} else {
				_, _ = fmt.Fprintf(conn, "250-localhost\r\n250 AUTH PLAIN\r\n")
			}
		case upper == "STARTTLS":
			if !f.startTLS {
				_, _ = fmt.Fprintf(conn, "502 command not implemented\r\n")
				continue
			}
			_, _ = fmt.Fprintf(conn, "220 2.0.0 Ready to start TLS\r\n")
			tlsConn := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{f.cert}, MinVersion: tls.VersionTLS12})
			if err := tlsConn.Handshake(); err != nil {
				return
			}
			conn = tlsConn
			reader = bufio.NewReader(conn)
			tlsActive = true
		case strings.HasPrefix(upper, "AUTH PLAIN"):
			if f.rejectAuth {
				message := f.authMessage
				if message == "" {
					message = "5.7.8 Authentication credentials invalid"
				}
				_, _ = fmt.Fprintf(conn, "535 %s\r\n", message)
				continue
			}
			_, _ = fmt.Fprintf(conn, "235 2.7.0 Authentication successful\r\n")
		case strings.HasPrefix(upper, "MAIL FROM"):
			_, _ = fmt.Fprintf(conn, "250 2.1.0 OK\r\n")
		case strings.HasPrefix(upper, "RCPT TO"):
			_, _ = fmt.Fprintf(conn, "250 2.1.5 OK\r\n")
		case upper == "DATA":
			_, _ = fmt.Fprintf(conn, "354 End data with <CR><LF>.<CR><LF>\r\n")
			var data strings.Builder
			for {
				dataLine, err := reader.ReadString('\n')
				if err != nil {
					return
				}
				if strings.TrimRight(dataLine, "\r\n") == "." {
					break
				}
				data.WriteString(dataLine)
			}
			f.mu.Lock()
			f.messages = append(f.messages, data.String())
			f.mu.Unlock()
			_, _ = fmt.Fprintf(conn, "250 2.0.0 OK queued\r\n")
		case upper == "QUIT":
			_, _ = fmt.Fprintf(conn, "221 2.0.0 Bye\r\n")
			return
		default:
			_, _ = fmt.Fprintf(conn, "250 OK\r\n")
		}
	}
}

func TestSMTPTransportVerifiedTLSCARequirementAndTimeout(t *testing.T) {
	server := startFakeSMTP(t, true, false)
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(server.certPEM) {
		t.Fatal("append server cert")
	}
	message := EmailMessage{
		Host: "127.0.0.1", Port: server.port, From: "pdm@example.test", To: "alice@example.test",
		Username: "pdm", Password: "smtp-secret-value", UseTLS: true, Subject: "hello", Body: "body",
		Timeout: 2 * time.Second, RootCAs: pool,
	}
	transport := smtpEmailTransport{}
	if err := transport.Send(context.Background(), message); err != nil {
		t.Fatalf("verified STARTTLS SMTP send: %v", err)
	}
	server.mu.Lock()
	if len(server.messages) != 1 || !strings.Contains(server.messages[0], "Subject: hello") || !strings.Contains(server.messages[0], "body") {
		t.Fatalf("SMTP messages = %+v", server.messages)
	}
	server.mu.Unlock()

	// Without the configured CA, self-signed verification must fail deterministically.
	untrusted := message
	untrusted.RootCAs = nil
	if code := failureCodeOf(t, transport.Send(context.Background(), untrusted)); code != "smtp_tls_failed" {
		t.Fatalf("untrusted SMTP TLS code = %q", code)
	}
	// Wrong hostname must also fail verification.
	wrongHost := message
	wrongHost.Host = "localhost"
	if code := failureCodeOf(t, transport.Send(context.Background(), wrongHost)); code != "smtp_tls_failed" {
		t.Fatalf("hostname mismatch SMTP TLS code = %q", code)
	}
	// A server without STARTTLS is rejected when TLS is requested.
	noTLS := startFakeSMTP(t, false, false)
	noTLSMessage := EmailMessage{
		Host: "127.0.0.1", Port: noTLS.port, From: "pdm@example.test", To: "alice@example.test",
		UseTLS: true, Subject: "x", Body: "y", Timeout: 2 * time.Second,
	}
	if code := failureCodeOf(t, transport.Send(context.Background(), noTLSMessage)); code != "smtp_tls_required" {
		t.Fatalf("no STARTTLS code = %q", code)
	}
	// Silent server hits configurable timeout classification.
	silent := startFakeSMTP(t, true, true)
	silentMessage := EmailMessage{
		Host: "127.0.0.1", Port: silent.port, From: "pdm@example.test", To: "alice@example.test",
		UseTLS: true, Subject: "x", Body: "y", Timeout: 40 * time.Millisecond,
	}
	start := time.Now()
	if code := failureCodeOf(t, transport.Send(context.Background(), silentMessage)); code != "smtp_timeout" {
		t.Fatalf("SMTP timeout code = %q", code)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("SMTP timeout took too long: %v", time.Since(start))
	}
}
