package egress

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/cubeplexai/cubepod/api/v1alpha1"
)

const (
	// DefaultLocalForwardMaxBodyBytes is the default 4 MiB request cap for local forwarders.
	DefaultLocalForwardMaxBodyBytes int64 = 4 * 1024 * 1024
	maxLocalForwardResponseBytes    int64 = 16 * 1024 * 1024
)

// ResolvedLocalForward is a validated local HTTP -> mTLS forwarder specification.
type ResolvedLocalForward struct {
	Listen         string
	TargetURL      string
	MaxBodyBytes   int64
	AllowedHeaders map[string]struct{}
}

// ParseLocalForwardsJSON parses a JSON array of LocalForwardSpec values.
func ParseLocalForwardsJSON(raw string) ([]v1alpha1.LocalForwardSpec, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	var specs []v1alpha1.LocalForwardSpec
	if err := json.Unmarshal([]byte(trimmed), &specs); err != nil {
		return nil, fmt.Errorf("invalid localForwards JSON: %w", err)
	}
	return specs, nil
}

// ValidateLocalForwards validates local forward specs and resolves targetPath against exchangeURL.
func ValidateLocalForwards(specs []v1alpha1.LocalForwardSpec, exchangeURL string) ([]ResolvedLocalForward, error) {
	if len(specs) == 0 {
		return nil, nil
	}
	var exchangeOrigin *url.URL
	if strings.TrimSpace(exchangeURL) != "" {
		parsed, err := url.Parse(strings.TrimSpace(exchangeURL))
		if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
			return nil, fmt.Errorf("exchangeUrl must be an https URL when resolving localForwards")
		}
		exchangeOrigin = parsed
	}

	seenListen := make(map[string]struct{}, len(specs))
	resolved := make([]ResolvedLocalForward, 0, len(specs))
	for i, spec := range specs {
		listen := strings.TrimSpace(spec.Listen)
		if err := validateLoopbackListen(listen); err != nil {
			return nil, fmt.Errorf("localForwards[%d]: %w", i, err)
		}
		if _, dup := seenListen[listen]; dup {
			return nil, fmt.Errorf("localForwards[%d]: duplicate listen address %q", i, listen)
		}
		seenListen[listen] = struct{}{}

		targetURL, err := resolveForwardTarget(spec, exchangeOrigin)
		if err != nil {
			return nil, fmt.Errorf("localForwards[%d]: %w", i, err)
		}

		maxBody := spec.MaxBodyBytes
		if maxBody <= 0 {
			maxBody = DefaultLocalForwardMaxBodyBytes
		}

		allowed := map[string]struct{}{
			http.CanonicalHeaderKey("Content-Type"): {},
		}
		for _, h := range spec.ForwardHeaders {
			name := strings.TrimSpace(h)
			if name == "" {
				continue
			}
			allowed[http.CanonicalHeaderKey(name)] = struct{}{}
		}

		resolved = append(resolved, ResolvedLocalForward{
			Listen:         listen,
			TargetURL:      targetURL,
			MaxBodyBytes:   maxBody,
			AllowedHeaders: allowed,
		})
	}
	return resolved, nil
}

func validateLoopbackListen(listen string) error {
	host, portStr, err := net.SplitHostPort(listen)
	if err != nil || portStr == "" {
		return fmt.Errorf("listen %q must be host:port", listen)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("listen port %q must be between 1 and 65535", portStr)
	}
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("listen host %q must be a loopback address", host)
	}
	return nil
}

func resolveForwardTarget(spec v1alpha1.LocalForwardSpec, exchangeOrigin *url.URL) (string, error) {
	targetPath := strings.TrimSpace(spec.TargetPath)
	targetURL := strings.TrimSpace(spec.TargetURL)
	if (targetPath == "") == (targetURL == "") {
		return "", errors.New("exactly one of targetPath or targetUrl must be set")
	}
	if targetPath != "" {
		if !strings.HasPrefix(targetPath, "/") || strings.HasPrefix(targetPath, "//") {
			return "", fmt.Errorf("targetPath %q must be a relative path starting with a single '/'", targetPath)
		}
		if exchangeOrigin == nil {
			return "", errors.New("targetPath requires exchangeUrl to be configured")
		}
		ref, err := url.Parse(targetPath)
		if err != nil || ref.Scheme != "" || ref.Host != "" || ref.User != nil {
			return "", fmt.Errorf("invalid targetPath %q", targetPath)
		}
		base := &url.URL{Scheme: exchangeOrigin.Scheme, Host: exchangeOrigin.Host}
		return base.ResolveReference(ref).String(), nil
	}
	parsed, err := url.Parse(targetURL)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return "", fmt.Errorf("targetUrl %q must be an https URL", targetURL)
	}
	return parsed.String(), nil
}

// NewLocalForwardHandler returns an HTTP handler that forwards requests over the provided mTLS client.
func NewLocalForwardHandler(fwd ResolvedLocalForward, client *http.Client) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > fwd.MaxBodyBytes {
			writeLocalForwardError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return
		}
		limited := http.MaxBytesReader(w, r.Body, fwd.MaxBodyBytes)
		body, err := io.ReadAll(limited)
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				writeLocalForwardError(w, http.StatusRequestEntityTooLarge, "request body too large")
				return
			}
			writeLocalForwardError(w, http.StatusBadRequest, "failed to read request body")
			return
		}

		req, err := http.NewRequestWithContext(r.Context(), r.Method, fwd.TargetURL, bytes.NewReader(body))
		if err != nil {
			writeLocalForwardError(w, http.StatusBadGateway, "failed to build upstream request")
			return
		}
		for name, values := range r.Header {
			canonical := http.CanonicalHeaderKey(name)
			if _, ok := fwd.AllowedHeaders[canonical]; !ok {
				continue
			}
			for _, v := range values {
				req.Header.Add(canonical, v)
			}
		}

		resp, err := client.Do(req)
		if err != nil {
			writeLocalForwardError(w, http.StatusBadGateway, fmt.Sprintf("upstream error: %v", err))
			return
		}
		defer func() { _ = resp.Body.Close() }()

		contentType := resp.Header.Get("Content-Type")
		if contentType == "" {
			contentType = "application/json"
		}
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, io.LimitReader(resp.Body, maxLocalForwardResponseBytes))
	})
}

func writeLocalForwardError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"success": false,
		"error":   msg,
	})
}
