package egress

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cubeplexai/cubepod/api/v1alpha1"
)

func TestValidateLocalForwards(t *testing.T) {
	resolved, err := ValidateLocalForwards([]v1alpha1.LocalForwardSpec{
		{
			Listen:         "127.0.0.1:8319",
			TargetPath:     "/api/v1/internal/context/dispatch",
			ForwardHeaders: []string{"x-codemode-command-id", "x-codemode-nonce"},
		},
	}, "https://backend.svc:8443/api/v1/internal/egress/exchange")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(resolved) != 1 {
		t.Fatalf("expected 1 forward, got %d", len(resolved))
	}
	if resolved[0].TargetURL != "https://backend.svc:8443/api/v1/internal/context/dispatch" {
		t.Fatalf("unexpected targetURL: %s", resolved[0].TargetURL)
	}
	if resolved[0].MaxBodyBytes != DefaultLocalForwardMaxBodyBytes {
		t.Fatalf("unexpected default maxBodyBytes: %d", resolved[0].MaxBodyBytes)
	}
	if _, ok := resolved[0].AllowedHeaders["X-Codemode-Nonce"]; !ok {
		t.Fatalf("expected canonicalized forward header in allowlist")
	}

	badCases := []struct {
		name        string
		specs       []v1alpha1.LocalForwardSpec
		exchangeURL string
	}{
		{
			name:        "non-loopback bind",
			specs:       []v1alpha1.LocalForwardSpec{{Listen: "0.0.0.0:8319", TargetURL: "https://a.local/x"}},
			exchangeURL: "https://a.local/ex",
		},
		{
			name:        "ephemeral port 0 rejected",
			specs:       []v1alpha1.LocalForwardSpec{{Listen: "127.0.0.1:0", TargetURL: "https://a.local/x"}},
			exchangeURL: "https://a.local/ex",
		},
		{
			name:        "out-of-range port rejected",
			specs:       []v1alpha1.LocalForwardSpec{{Listen: "127.0.0.1:99999", TargetURL: "https://a.local/x"}},
			exchangeURL: "https://a.local/ex",
		},
		{
			name:        "protocol-relative targetPath host override rejected",
			specs:       []v1alpha1.LocalForwardSpec{{Listen: "127.0.0.1:8319", TargetPath: "//evil.com/x"}},
			exchangeURL: "https://a.local/ex",
		},
		{
			name:        "targetPath without exchangeUrl",
			specs:       []v1alpha1.LocalForwardSpec{{Listen: "127.0.0.1:8319", TargetPath: "/x"}},
			exchangeURL: "",
		},
		{
			name:        "http targetUrl rejected",
			specs:       []v1alpha1.LocalForwardSpec{{Listen: "127.0.0.1:8319", TargetURL: "http://a.local/x"}},
			exchangeURL: "https://a.local/ex",
		},
		{
			name: "both targetPath and targetUrl",
			specs: []v1alpha1.LocalForwardSpec{{
				Listen:     "127.0.0.1:8319",
				TargetPath: "/x",
				TargetURL:  "https://a.local/x",
			}},
			exchangeURL: "https://a.local/ex",
		},
		{
			name: "duplicate listen",
			specs: []v1alpha1.LocalForwardSpec{
				{Listen: "127.0.0.1:8319", TargetURL: "https://a.local/x"},
				{Listen: "127.0.0.1:8319", TargetURL: "https://a.local/y"},
			},
			exchangeURL: "https://a.local/ex",
		},
	}
	for _, tc := range badCases {
		if _, err := ValidateLocalForwards(tc.specs, tc.exchangeURL); err == nil {
			t.Errorf("%s: expected validation error, got nil", tc.name)
		}
	}
}

func TestLocalForwardHandlerMTLSAndLimits(t *testing.T) {
	caCert, caKey := mustSelfSignedCA(t)
	srvCert := mustSignedCert(t, caCert, caKey, "backend.local", []net.IP{net.ParseIP("127.0.0.1")}, false)
	cliCert := mustSignedCert(t, caCert, caKey, "sbx-test-123", nil, true)

	pool := x509.NewCertPool()
	pool.AddCert(caCert)

	var seenCN string
	var seenNonce string
	var seenDropped string
	var seenBody string

	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil && len(r.TLS.PeerCertificates) > 0 {
			seenCN = r.TLS.PeerCertificates[0].Subject.CommonName
		}
		seenNonce = r.Header.Get("X-Test-Nonce")
		seenDropped = r.Header.Get("X-Unlisted")
		raw, _ := io.ReadAll(r.Body)
		seenBody = string(raw)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":true,"result":"ok"}`))
	}))
	upstream.TLS = &tls.Config{
		Certificates: []tls.Certificate{srvCert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    pool,
		MinVersion:   tls.VersionTLS12,
	}
	upstream.StartTLS()
	defer upstream.Close()

	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				Certificates: []tls.Certificate{cliCert},
				RootCAs:      pool,
				MinVersion:   tls.VersionTLS12,
			},
		},
	}

	resolved, err := ValidateLocalForwards([]v1alpha1.LocalForwardSpec{
		{
			Listen:         "127.0.0.1:8319",
			TargetURL:      upstream.URL + "/api/v1/internal/context/dispatch",
			MaxBodyBytes:   64,
			ForwardHeaders: []string{"x-test-nonce"},
		},
	}, "")
	if err != nil {
		t.Fatalf("validate failed: %v", err)
	}

	localSrv := httptest.NewServer(NewLocalForwardHandler(resolved[0], client))
	defer localSrv.Close()

	// Allowed headers + mTLS forwarding
	req, _ := http.NewRequest(http.MethodPost, localSrv.URL, strings.NewReader(`{"action":"tool_list"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Test-Nonce", "n-1")
	req.Header.Set("X-Unlisted", "should-drop")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("local request failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	if seenCN != "sbx-test-123" || seenNonce != "n-1" || seenDropped != "" || seenBody != `{"action":"tool_list"}` {
		t.Fatalf("unexpected upstream view: cn=%q nonce=%q dropped=%q body=%q", seenCN, seenNonce, seenDropped, seenBody)
	}

	// Oversized body -> 413
	bigResp, err := http.Post(localSrv.URL, "application/json", strings.NewReader(strings.Repeat("a", 128)))
	if err != nil {
		t.Fatalf("big post failed: %v", err)
	}
	defer func() { _ = bigResp.Body.Close() }()
	if bigResp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413, got %d", bigResp.StatusCode)
	}
	var errPayload map[string]any
	if err := json.NewDecoder(bigResp.Body).Decode(&errPayload); err != nil || errPayload["success"] != false {
		t.Fatalf("expected JSON error body, got %v (%v)", errPayload, err)
	}
}

func mustSelfSignedCA(t *testing.T) (*x509.Certificate, *rsa.PrivateKey) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert, key
}

func mustSignedCert(t *testing.T, ca *x509.Certificate, caKey *rsa.PrivateKey, cn string, ips []net.IP, client bool) tls.Certificate {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	usage := x509.ExtKeyUsageServerAuth
	if client {
		usage = x509.ExtKeyUsageClientAuth
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{usage},
		IPAddresses:  ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  key,
	}
}
