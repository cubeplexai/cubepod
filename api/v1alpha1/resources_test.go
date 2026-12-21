package v1alpha1

import "testing"

func TestParseCPUMillicores(t *testing.T) {
	cases := []struct {
		in      string
		want    int64
		wantErr bool
	}{
		{"500m", 500, false},
		{"2000m", 2000, false},
		{"1", 1000, false},
		{"2", 2000, false},
		{"0.5", 500, false},
		{"1.5", 1500, false},
		{" 4 ", 4000, false},
		{"", 0, true},
		{"0", 0, true},
		{"0m", 0, true},
		{"-1", 0, true},
		{"-500m", 0, true},
		{"2Gi", 0, true},
		{"1e3", 0, true},
		{"abc", 0, true},
	}
	for _, tc := range cases {
		got, err := ParseCPUMillicores(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseCPUMillicores(%q) = %d, want error", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseCPUMillicores(%q) unexpected err: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseCPUMillicores(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestParseMemoryBytes(t *testing.T) {
	cases := []struct {
		in      string
		want    int64
		wantErr bool
	}{
		{"512Mi", 512 << 20, false},
		{"2048Mi", 2048 << 20, false},
		{"4Gi", 4 << 30, false},
		{"1.5Gi", (3 << 30) / 2, false},
		{"1024Ki", 1024 << 10, false},
		{"1Ti", 1 << 40, false},
		{"2G", 2_000_000_000, false},
		{"512M", 512_000_000, false},
		{"1048576", 1048576, false},
		{"", 0, true},
		{"0Gi", 0, true},
		{"-2Gi", 0, true},
		{"4GB", 0, true},
		{"abc", 0, true},
	}
	for _, tc := range cases {
		got, err := ParseMemoryBytes(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseMemoryBytes(%q) = %d, want error", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseMemoryBytes(%q) unexpected err: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseMemoryBytes(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestResourceViewConversions(t *testing.T) {
	if got := CPUCountFromLimit("500m"); got != 1 {
		t.Fatalf("CPUCountFromLimit(500m) = %d, want 1", got)
	}
	if got := CPUCountFromLimit("2"); got != 2 {
		t.Fatalf("CPUCountFromLimit(2) = %d, want 2", got)
	}
	if got := CPUCountFromLimit("2.5"); got != 3 {
		t.Fatalf("CPUCountFromLimit(2.5) = %d, want 3", got)
	}
	if got := MemoryMBFromLimit("4Gi"); got != 4096 {
		t.Fatalf("MemoryMBFromLimit(4Gi) = %d, want 4096", got)
	}
	if got := MemoryMBFromLimit("2048Mi"); got != 2048 {
		t.Fatalf("MemoryMBFromLimit(2048Mi) = %d, want 2048", got)
	}
	if got := MemoryMBFromLimit("invalid"); got != 0 {
		t.Fatalf("MemoryMBFromLimit(invalid) = %d, want 0", got)
	}
}

func TestValidateAndClampResourceRequirements(t *testing.T) {
	valid := &ResourceRequirements{
		CPURequest:    "500m",
		CPULimit:      "2",
		MemoryRequest: "1Gi",
		MemoryLimit:   "4Gi",
	}
	if err := ValidateResourceRequirements(valid); err != nil {
		t.Fatalf("expected valid resources, got err: %v", err)
	}

	reqExceedsLimit := &ResourceRequirements{
		CPURequest: "4",
		CPULimit:   "2",
	}
	if err := ValidateResourceRequirements(reqExceedsLimit); err == nil {
		t.Fatal("expected error when cpuRequest > cpuLimit")
	}

	memReqExceedsLimit := &ResourceRequirements{
		MemoryRequest: "8Gi",
		MemoryLimit:   "4Gi",
	}
	if err := ValidateResourceRequirements(memReqExceedsLimit); err == nil {
		t.Fatal("expected error when memoryRequest > memoryLimit")
	}

	clamp := ResourceRequirements{
		CPURequest:    "1",
		CPULimit:      "500m",
		MemoryRequest: "2Gi",
		MemoryLimit:   "1Gi",
	}
	ClampResourceRequests(&clamp)
	if clamp.CPURequest != "500m" || clamp.MemoryRequest != "1Gi" {
		t.Fatalf("expected requests clamped to limits, got %+v", clamp)
	}
}
