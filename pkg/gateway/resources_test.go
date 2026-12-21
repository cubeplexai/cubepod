package gateway_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cubeplexai/cubepod/api/v1alpha1"
	"github.com/cubeplexai/cubepod/pkg/controller"
	"github.com/cubeplexai/cubepod/pkg/gateway"
)

func TestCreateSandbox_ExtensionResourceOverrideAndLifecyclePreservation(t *testing.T) {
	memKube := controller.NewMemoryKubeClient()
	reconciler := controller.NewReconciler(
		controller.WithKubeClient(memKube),
		controller.WithE2BTemplateAPI(true),
	)
	srv := gateway.NewServer(reconciler)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Create sandbox with extension.resource override
	body := []byte(`{"templateID":"cubeplex-ubuntu24-desktop","extension":{"resource":{"cpu":"4","memory":"8Gi"}}}`)
	resp, err := http.Post(ts.URL+"/sandboxes", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("POST /sandboxes failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 Created, got %d", resp.StatusCode)
	}

	var rec gateway.SandboxRecord
	if err := json.NewDecoder(resp.Body).Decode(&rec); err != nil {
		t.Fatalf("decode response failed: %v", err)
	}
	if rec.CPUCount != 4 || rec.MemoryMB != 8192 {
		t.Fatalf("expected response cpuCount=4 memoryMB=8192, got %d / %d", rec.CPUCount, rec.MemoryMB)
	}
	if rec.Resources == nil || rec.Resources.CPULimit != "4" || rec.Resources.MemoryLimit != "8Gi" {
		t.Fatalf("expected rec.Resources 4 / 8Gi, got %+v", rec.Resources)
	}

	pod, ok := memKube.GetPod("cubepod-workloads", rec.SandboxID)
	if !ok {
		t.Fatalf("expected pod %s to exist", rec.SandboxID)
	}
	var sbRes v1alpha1.ResourceRequirements
	for _, c := range pod.Containers {
		if c.Name == "sandbox" {
			sbRes = c.Resources
		}
	}
	if sbRes.CPULimit != "4" || sbRes.MemoryLimit != "8Gi" {
		t.Fatalf("expected pod sandbox limits 4 / 8Gi, got %+v", sbRes)
	}

	// 2. Pause and resume (connect) must preserve the overridden resources on the recreated pod
	pauseResp, err := http.Post(ts.URL+"/sandboxes/"+rec.SandboxID+"/pause", "application/json", nil)
	if err != nil {
		t.Fatalf("pause failed: %v", err)
	}
	_ = pauseResp.Body.Close()
	if pauseResp.StatusCode != http.StatusOK && pauseResp.StatusCode != http.StatusNoContent {
		t.Fatalf("expected 200/204 on pause, got %d", pauseResp.StatusCode)
	}

	connResp, err := http.Post(ts.URL+"/sandboxes/"+rec.SandboxID+"/connect", "application/json", nil)
	if err != nil {
		t.Fatalf("connect failed: %v", err)
	}
	_ = connResp.Body.Close()
	if connResp.StatusCode != http.StatusOK && connResp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 200/201 on connect, got %d", connResp.StatusCode)
	}

	resumedPod, ok := memKube.GetPod("cubepod-workloads", rec.SandboxID)
	if !ok {
		t.Fatalf("expected resumed pod %s to exist", rec.SandboxID)
	}
	sbRes = v1alpha1.ResourceRequirements{}
	for _, c := range resumedPod.Containers {
		if c.Name == "sandbox" {
			sbRes = c.Resources
		}
	}
	if sbRes.CPULimit != "4" || sbRes.MemoryLimit != "8Gi" {
		t.Fatalf("expected resumed pod sandbox limits 4 / 8Gi, got %+v", sbRes)
	}
}

func TestCreateSandbox_InvalidExtensionResourceReturns400JSON(t *testing.T) {
	reconciler := controller.NewReconciler(controller.WithE2BTemplateAPI(true))
	srv := gateway.NewServer(reconciler)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	badPayloads := []string{
		`{"templateID":"cubeplex-ubuntu24-desktop","extension":{"resource":{"memory":"-4Gi"}}}`,
		`{"templateID":"cubeplex-ubuntu24-desktop","extension":{"resource":{"cpu":"not-a-cpu"}}}`,
		`{"templateID":"cubeplex-ubuntu24-desktop","extension":{"resource":{"cpu":"1","cpuRequest":"2"}}}`,
		`{"templateID":"cubeplex-ubuntu24-desktop","extension":{"resource":{"memory":"1Gi","memoryRequest":"2Gi"}}}`,
	}
	for _, payload := range badPayloads {
		resp, err := http.Post(ts.URL+"/sandboxes", "application/json", bytes.NewReader([]byte(payload)))
		if err != nil {
			t.Fatalf("POST /sandboxes failed: %v", err)
		}
		var errBody struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		}
		decErr := json.NewDecoder(resp.Body).Decode(&errBody)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("payload %s: expected 400, got %d", payload, resp.StatusCode)
		}
		if decErr != nil || errBody.Code != http.StatusBadRequest || errBody.Message == "" {
			t.Fatalf("payload %s: expected E2B JSON error, got err=%v body=%+v", payload, decErr, errBody)
		}
	}
}
