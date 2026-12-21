package v1alpha1

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// ParseCPUMillicores parses a positive Kubernetes CPU quantity (e.g., "500m", "1", "2.5")
// into millicores.
func ParseCPUMillicores(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, fmt.Errorf("empty CPU quantity")
	}
	if strings.HasSuffix(s, "m") {
		numStr := strings.TrimSuffix(s, "m")
		if numStr == "" || strings.ContainsAny(numStr, "+- \t") {
			return 0, fmt.Errorf("invalid CPU quantity %q", raw)
		}
		v, err := strconv.ParseInt(numStr, 10, 64)
		if err != nil || v <= 0 {
			return 0, fmt.Errorf("invalid CPU quantity %q", raw)
		}
		return v, nil
	}
	if strings.ContainsAny(s, "+-eE \t") {
		return 0, fmt.Errorf("invalid CPU quantity %q", raw)
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 {
		return 0, fmt.Errorf("invalid CPU quantity %q", raw)
	}
	mc := math.Round(f * 1000)
	if mc < 1 || mc > math.MaxInt64/2 {
		return 0, fmt.Errorf("CPU quantity out of range: %q", raw)
	}
	return int64(mc), nil
}

// ParseMemoryBytes parses a positive Kubernetes memory/storage quantity
// (e.g., "512Mi", "4Gi", "2048M", "1073741824") into bytes.
func ParseMemoryBytes(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, fmt.Errorf("empty memory quantity")
	}
	if strings.ContainsAny(s, "+-eE \t") {
		return 0, fmt.Errorf("invalid memory quantity %q", raw)
	}

	type suffixMul struct {
		suffix string
		mul    float64
	}
	suffixes := []suffixMul{
		{"Ti", float64(int64(1) << 40)},
		{"Gi", float64(int64(1) << 30)},
		{"Mi", float64(int64(1) << 20)},
		{"Ki", float64(int64(1) << 10)},
		{"T", 1e12},
		{"G", 1e9},
		{"M", 1e6},
		{"K", 1e3},
		{"k", 1e3},
	}

	mul := 1.0
	numStr := s
	for _, sm := range suffixes {
		if strings.HasSuffix(s, sm.suffix) {
			numStr = strings.TrimSuffix(s, sm.suffix)
			mul = sm.mul
			break
		}
	}
	if numStr == "" {
		return 0, fmt.Errorf("invalid memory quantity %q", raw)
	}
	f, err := strconv.ParseFloat(numStr, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 {
		return 0, fmt.Errorf("invalid memory quantity %q", raw)
	}
	bytes := math.Round(f * mul)
	if bytes < 1 || bytes > float64(math.MaxInt64/2) {
		return 0, fmt.Errorf("memory quantity out of range: %q", raw)
	}
	return int64(bytes), nil
}

// CPUCountFromLimit converts a Kubernetes CPU quantity into a positive whole vCPU count
// for E2B metadata views (rounding up fractional cores, minimum 1). Returns 0 if invalid.
func CPUCountFromLimit(raw string) int32 {
	mc, err := ParseCPUMillicores(raw)
	if err != nil {
		return 0
	}
	cores := (mc + 999) / 1000
	if cores < 1 {
		cores = 1
	}
	if cores > math.MaxInt32 {
		return math.MaxInt32
	}
	return int32(cores)
}

// MemoryMBFromLimit converts a Kubernetes memory quantity into MiB for E2B metadata views
// (minimum 1). Returns 0 if invalid.
func MemoryMBFromLimit(raw string) int32 {
	b, err := ParseMemoryBytes(raw)
	if err != nil {
		return 0
	}
	const mib = int64(1) << 20
	mb := (b + mib/2) / mib
	if mb < 1 {
		mb = 1
	}
	if mb > math.MaxInt32 {
		return math.MaxInt32
	}
	return int32(mb)
}

// ValidateResourceRequirements validates non-empty CPU/memory quantities and ensures
// requests do not exceed limits when both are specified.
func ValidateResourceRequirements(r *ResourceRequirements) error {
	if r == nil {
		return nil
	}
	var cpuReq, cpuLim int64
	if strings.TrimSpace(r.CPURequest) != "" {
		v, err := ParseCPUMillicores(r.CPURequest)
		if err != nil {
			return fmt.Errorf("invalid cpuRequest: %w", err)
		}
		cpuReq = v
	}
	if strings.TrimSpace(r.CPULimit) != "" {
		v, err := ParseCPUMillicores(r.CPULimit)
		if err != nil {
			return fmt.Errorf("invalid cpu: %w", err)
		}
		cpuLim = v
	}
	if cpuReq > 0 && cpuLim > 0 && cpuReq > cpuLim {
		return fmt.Errorf("cpuRequest (%s) exceeds cpu limit (%s)", r.CPURequest, r.CPULimit)
	}

	var memReq, memLim int64
	if strings.TrimSpace(r.MemoryRequest) != "" {
		v, err := ParseMemoryBytes(r.MemoryRequest)
		if err != nil {
			return fmt.Errorf("invalid memoryRequest: %w", err)
		}
		memReq = v
	}
	if strings.TrimSpace(r.MemoryLimit) != "" {
		v, err := ParseMemoryBytes(r.MemoryLimit)
		if err != nil {
			return fmt.Errorf("invalid memory: %w", err)
		}
		memLim = v
	}
	if memReq > 0 && memLim > 0 && memReq > memLim {
		return fmt.Errorf("memoryRequest (%s) exceeds memory limit (%s)", r.MemoryRequest, r.MemoryLimit)
	}
	return nil
}

// ClampResourceRequests ensures CPURequest <= CPULimit and MemoryRequest <= MemoryLimit
// so applying a smaller per-sandbox limit on top of a template's default request never
// produces an invalid Kubernetes Pod spec.
func ClampResourceRequests(r *ResourceRequirements) {
	if r == nil {
		return
	}
	if r.CPURequest != "" && r.CPULimit != "" {
		req, errReq := ParseCPUMillicores(r.CPURequest)
		lim, errLim := ParseCPUMillicores(r.CPULimit)
		if errReq == nil && errLim == nil && req > lim {
			r.CPURequest = r.CPULimit
		}
	}
	if r.MemoryRequest != "" && r.MemoryLimit != "" {
		req, errReq := ParseMemoryBytes(r.MemoryRequest)
		lim, errLim := ParseMemoryBytes(r.MemoryLimit)
		if errReq == nil && errLim == nil && req > lim {
			r.MemoryRequest = r.MemoryLimit
		}
	}
}
