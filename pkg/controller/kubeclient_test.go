package controller_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cubeplexai/cubepod/api/v1alpha1"
	"github.com/cubeplexai/cubepod/pkg/controller"
)

type mockK8sServer struct {
	mu           sync.RWMutex
	pvcs         map[string]map[string]any
	pods         map[string]map[string]any
	conflictNext map[string]bool
	deletedPVCs  []string
	deletedPods  []string
}

func newMockK8sServer() (*mockK8sServer, *httptest.Server) {
	m := &mockK8sServer{
		pvcs:         make(map[string]map[string]any),
		pods:         make(map[string]map[string]any),
		conflictNext: make(map[string]bool),
	}

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()

		path := r.URL.Path

		// PVC endpoints: /api/v1/namespaces/{ns}/persistentvolumeclaims[/{name}]
		if strings.HasPrefix(path, "/api/v1/namespaces/cubepod-workloads/persistentvolumeclaims") {
			sub := strings.TrimPrefix(path, "/api/v1/namespaces/cubepod-workloads/persistentvolumeclaims")
			if sub == "" || sub == "/" {
				if r.Method == http.MethodPost {
					if m.conflictNext["pvc"] {
						m.conflictNext["pvc"] = false
						http.Error(w, `{"kind":"Status","status":"Failure","reason":"AlreadyExists","code":409}`, http.StatusConflict)
						return
					}
					var body map[string]any
					_ = json.NewDecoder(r.Body).Decode(&body)
					meta := body["metadata"].(map[string]any)
					name := meta["name"].(string)
					m.pvcs[name] = body
					w.WriteHeader(http.StatusCreated)
					_ = json.NewEncoder(w).Encode(body)
					return
				}
			} else {
				pvcName := strings.TrimPrefix(sub, "/")
				if r.Method == http.MethodDelete {
					m.deletedPVCs = append(m.deletedPVCs, pvcName)
					delete(m.pvcs, pvcName)
					w.WriteHeader(http.StatusOK)
					_ = json.NewEncoder(w).Encode(map[string]string{"status": "Success"})
					return
				}
			}
		}

		// Pod endpoints: /api/v1/namespaces/{ns}/pods[/{name}]
		if strings.HasPrefix(path, "/api/v1/namespaces/cubepod-workloads/pods") {
			sub := strings.TrimPrefix(path, "/api/v1/namespaces/cubepod-workloads/pods")
			if sub == "" || sub == "/" {
				if r.Method == http.MethodGet {
					selector := r.URL.Query().Get("labelSelector")
					var items []map[string]any
					for _, p := range m.pods {
						meta, _ := p["metadata"].(map[string]any)
						labels, _ := meta["labels"].(map[string]any)
						if selector != "" {
							parts := strings.Split(selector, "=")
							if len(parts) == 2 {
								k, v := parts[0], parts[1]
								if labels == nil || labels[k] != v {
									continue
								}
							}
						}
						items = append(items, p)
					}
					w.WriteHeader(http.StatusOK)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"apiVersion": "v1",
						"kind":       "PodList",
						"items":      items,
					})
					return
				}
				if r.Method == http.MethodPost {
					if m.conflictNext["pod"] {
						m.conflictNext["pod"] = false
						http.Error(w, `{"kind":"Status","status":"Failure","reason":"AlreadyExists","code":409}`, http.StatusConflict)
						return
					}
					var body map[string]any
					_ = json.NewDecoder(r.Body).Decode(&body)
					meta := body["metadata"].(map[string]any)
					name := meta["name"].(string)
					m.pods[name] = body
					w.WriteHeader(http.StatusCreated)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"metadata": body["metadata"],
						"status": map[string]any{
							"podIP": "10.244.2.55",
						},
					})
					return
				}
			} else {
				podName := strings.TrimPrefix(sub, "/")
				if r.Method == http.MethodGet {
					w.WriteHeader(http.StatusOK)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"metadata": map[string]any{"name": podName},
						"status":   map[string]any{"podIP": "10.244.2.55"},
					})
					return
				}
				if r.Method == http.MethodDelete {
					m.deletedPods = append(m.deletedPods, podName)
					delete(m.pods, podName)
					w.WriteHeader(http.StatusOK)
					_ = json.NewEncoder(w).Encode(map[string]string{"status": "Success"})
					return
				}
			}
		}

		http.NotFound(w, r)
	})

	server := httptest.NewServer(handler)
	return m, server
}

func TestRESTKubeClient_Direct(t *testing.T) {
	mock, ts := newMockK8sServer()
	defer ts.Close()

	client := controller.NewRESTKubeClient(ts.URL, "cubepod-workloads", "test-bearer-token", ts.Client())

	ctx := context.Background()

	// 1. EnsurePVC
	pvc := controller.BlockPVCManifest{
		Name:             "test-pvc",
		StorageClassName: "standard",
		VolumeMode:       "Block",
		Size:             "10Gi",
		AccessModes:      []string{"ReadWriteOnce"},
	}
	if err := client.EnsurePVC(ctx, pvc); err != nil {
		t.Fatalf("EnsurePVC failed: %v", err)
	}

	mock.mu.RLock()
	if _, ok := mock.pvcs["test-pvc"]; !ok {
		t.Fatal("expected test-pvc in mock APIServer")
	}
	mock.mu.RUnlock()

	// 2. EnsurePVC with 409 Conflict -> should succeed idempotently
	mock.mu.Lock()
	mock.conflictNext["pvc"] = true
	mock.mu.Unlock()

	if err := client.EnsurePVC(ctx, pvc); err != nil {
		t.Fatalf("EnsurePVC on 409 Conflict should succeed, got: %v", err)
	}

	// 3. EnsurePod
	pod := controller.PodManifest{
		Name:             "test-pod",
		RuntimeClassName: "kata-qemu",
		Containers: []controller.ContainerManifest{
			{Name: "sandbox", Image: "ubuntu:24.04"},
		},
	}
	ip, err := client.EnsurePod(ctx, pod)
	if err != nil {
		t.Fatalf("EnsurePod failed: %v", err)
	}
	if ip != "10.244.2.55" {
		t.Fatalf("expected podIP 10.244.2.55, got %s", ip)
	}

	// 4. EnsurePod with 409 Conflict -> should return ErrPodAlreadyExists and existing IP
	mock.mu.Lock()
	mock.conflictNext["pod"] = true
	mock.mu.Unlock()

	ip2, err := client.EnsurePod(ctx, pod)
	if !errors.Is(err, controller.ErrPodAlreadyExists) {
		t.Fatalf("EnsurePod on 409 Conflict should return ErrPodAlreadyExists, got: %v", err)
	}
	if ip2 != "10.244.2.55" {
		t.Fatalf("expected podIP 10.244.2.55 from GET, got %s", ip2)
	}

	// 5. DeletePod
	if err := client.DeletePod(ctx, "cubepod-workloads", "test-pod"); err != nil {
		t.Fatalf("DeletePod failed: %v", err)
	}
	mock.mu.RLock()
	if len(mock.deletedPods) == 0 || mock.deletedPods[0] != "test-pod" {
		t.Fatalf("expected test-pod deleted, got %v", mock.deletedPods)
	}
	mock.mu.RUnlock()

	// 6. DeletePVC
	if err := client.DeletePVC(ctx, "cubepod-workloads", "test-pvc"); err != nil {
		t.Fatalf("DeletePVC failed: %v", err)
	}
	mock.mu.RLock()
	if len(mock.deletedPVCs) == 0 || mock.deletedPVCs[0] != "test-pvc" {
		t.Fatalf("expected test-pvc deleted, got %v", mock.deletedPVCs)
	}
	mock.mu.RUnlock()
}

func TestReconciler_WithRESTKubeClient_FullLifecycle(t *testing.T) {
	mock, ts := newMockK8sServer()
	defer ts.Close()

	client := controller.NewRESTKubeClient(ts.URL, "cubepod-workloads", "test-token", ts.Client())
	r := controller.NewReconciler(
		controller.WithKubeClient(client),
		controller.WithNamespace("cubepod-workloads"),
	)

	ctx := context.Background()

	// 1. Initial Reconcile Running -> creates dual block PVCs and Kata Pod
	spec := v1alpha1.PodBoxSpec{
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
	}
	status, err := r.Reconcile(ctx, "sandbox-app", spec)
	if err != nil {
		t.Fatalf("reconcile Running failed: %v", err)
	}
	if status.Phase != v1alpha1.PodBoxPhaseRunning {
		t.Fatalf("expected Running phase, got %s", status.Phase)
	}
	if status.PodIP != "10.244.2.55" {
		t.Fatalf("expected PodIP 10.244.2.55, got %s", status.PodIP)
	}

	mock.mu.RLock()
	if _, ok := mock.pvcs["sandbox-app-rootfs-pvc"]; !ok {
		t.Fatal("expected sandbox-app-rootfs-pvc created in APIServer")
	}
	if _, ok := mock.pvcs["sandbox-app-workspace-pvc"]; !ok {
		t.Fatal("expected sandbox-app-workspace-pvc created in APIServer")
	}
	if _, ok := mock.pods["sandbox-app"]; !ok {
		t.Fatal("expected sandbox-app created in APIServer")
	}
	mock.mu.RUnlock()

	// 2. Pause sandbox -> deletes Pod, keeps both PVCs
	spec.DesiredState = v1alpha1.DesiredStatePaused
	statusPaused, err := r.Reconcile(ctx, "sandbox-app", spec)
	if err != nil {
		t.Fatalf("reconcile Paused failed: %v", err)
	}
	if statusPaused.Phase != v1alpha1.PodBoxPhasePaused {
		t.Fatalf("expected Paused phase, got %s", statusPaused.Phase)
	}

	mock.mu.RLock()
	var podDeleted bool
	for _, p := range mock.deletedPods {
		if p == "sandbox-app" {
			podDeleted = true
			break
		}
	}
	if !podDeleted {
		t.Fatal("expected sandbox-app deleted on pause")
	}
	if _, ok := mock.pvcs["sandbox-app-rootfs-pvc"]; !ok {
		t.Fatal("rootfs PVC must remain intact on pause")
	}
	if _, ok := mock.pvcs["sandbox-app-workspace-pvc"]; !ok {
		t.Fatal("workspace PVC must remain intact on pause")
	}
	mock.mu.RUnlock()

	// 3. Resume sandbox -> re-creates Pod
	spec.DesiredState = v1alpha1.DesiredStateRunning
	statusResumed, err := r.Reconcile(ctx, "sandbox-app", spec)
	if err != nil {
		t.Fatalf("reconcile Resume failed: %v", err)
	}
	if statusResumed.Phase != v1alpha1.PodBoxPhaseRunning {
		t.Fatalf("expected Running phase, got %s", statusResumed.Phase)
	}

	// 4. Reset RootFS to gen 2 -> deletes gen1 rootfs PVC, creates gen2 rootfs PVC, preserves workspace PVC
	spec.RootfsGeneration = 2
	statusGen2, err := r.Reconcile(ctx, "sandbox-app", spec)
	if err != nil {
		t.Fatalf("reconcile Gen2 failed: %v", err)
	}
	if statusGen2.RootfsPVCName != "sandbox-app-rootfs-gen2-pvc" {
		t.Fatalf("expected gen2 rootfs PVC name, got %s", statusGen2.RootfsPVCName)
	}

	mock.mu.RLock()
	var oldPVCDeleted bool
	for _, p := range mock.deletedPVCs {
		if p == "sandbox-app-rootfs-pvc" {
			oldPVCDeleted = true
			break
		}
	}
	if !oldPVCDeleted {
		t.Fatal("expected old rootfs PVC deleted on generation reset")
	}
	if _, ok := mock.pvcs["sandbox-app-rootfs-gen2-pvc"]; !ok {
		t.Fatal("expected new gen2 rootfs PVC created in APIServer")
	}
	if _, ok := mock.pvcs["sandbox-app-workspace-pvc"]; !ok {
		t.Fatal("workspace PVC must remain intact across RootFS reset")
	}
	mock.mu.RUnlock()

	// 5. CoW Fork -> creates child PVCs with dataSource
	forkSpec := v1alpha1.PodBoxSpec{
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
		ForkFrom:         &v1alpha1.ForkSource{PodBoxName: "sandbox-app"},
	}
	_, err = r.Reconcile(ctx, "sandbox-fork", forkSpec)
	if err != nil {
		t.Fatalf("reconcile Fork failed: %v", err)
	}

	mock.mu.RLock()
	forkRootfsPVC, ok := mock.pvcs["sandbox-fork-rootfs-pvc"]
	if !ok {
		t.Fatal("expected sandbox-fork-rootfs-pvc created in APIServer")
	}
	forkSpecMap := forkRootfsPVC["spec"].(map[string]any)
	ds, ok := forkSpecMap["dataSource"].(map[string]any)
	if !ok || ds["name"] != "sandbox-app-rootfs-gen2-pvc" {
		t.Fatalf("expected dataSource pointing to parent active rootfs PVC (sandbox-app-rootfs-gen2-pvc), got %v", ds)
	}
	mock.mu.RUnlock()

	// 6. Delete sandbox -> removes Pod and both PVCs
	if err := r.Delete(ctx, "sandbox-app"); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}
	mock.mu.RLock()
	var foundRootfsDel, foundWsDel bool
	for _, p := range mock.deletedPVCs {
		if p == "sandbox-app-rootfs-gen2-pvc" {
			foundRootfsDel = true
		}
		if p == "sandbox-app-workspace-pvc" {
			foundWsDel = true
		}
	}
	mock.mu.RUnlock()

	if !foundRootfsDel || !foundWsDel {
		t.Fatalf("expected delete of both PVCs on sandbox delete, got deletedPVCs: %v", mock.deletedPVCs)
	}
}

func TestControllerManager_HealthzAndMetrics(t *testing.T) {
	r := controller.NewReconciler()
	ctx := context.Background()

	// Setup: 1 Running, 1 Paused, 1 WarmPool with 2 replicas
	_, _ = r.Reconcile(ctx, "running-box", v1alpha1.PodBoxSpec{
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
	})
	_, _ = r.Reconcile(ctx, "paused-box", v1alpha1.PodBoxSpec{
		DesiredState:     v1alpha1.DesiredStatePaused,
		RootfsGeneration: 1,
	})
	_, _ = r.ReconcileWarmPool(ctx, "pool-metric", v1alpha1.PodWarmPoolSpec{
		TemplateRef: "ubuntu:24.04",
		Replicas:    2,
	})

	mgr := controller.NewControllerManager(r, ":8081", 100*time.Millisecond)
	ts := httptest.NewServer(mgr.Handler())
	defer ts.Close()

	// 1. GET /healthz
	respHealth, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz failed: %v", err)
	}
	defer respHealth.Body.Close()
	if respHealth.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK from /healthz, got %d", respHealth.StatusCode)
	}
	var healthBody map[string]string
	_ = json.NewDecoder(respHealth.Body).Decode(&healthBody)
	if healthBody["status"] != "ok" || healthBody["component"] != "cubepod-controller" {
		t.Fatalf("unexpected healthz response: %v", healthBody)
	}

	// 2. GET /metrics (Prometheus text)
	respMetrics, err := http.Get(ts.URL + "/metrics")
	if err != nil {
		t.Fatalf("GET /metrics failed: %v", err)
	}
	defer respMetrics.Body.Close()
	if respMetrics.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK from /metrics, got %d", respMetrics.StatusCode)
	}
	bodyBytes, _ := io.ReadAll(respMetrics.Body)
	bodyStr := string(bodyBytes)

	if !strings.Contains(bodyStr, "cubepod_active_sandboxes 1") {
		t.Fatalf("expected cubepod_active_sandboxes 1 in metrics, got:\n%s", bodyStr)
	}
	if !strings.Contains(bodyStr, "cubepod_paused_sandboxes 1") {
		t.Fatalf("expected cubepod_paused_sandboxes 1 in metrics, got:\n%s", bodyStr)
	}
	if !strings.Contains(bodyStr, "cubepod_warmpool_ready 2") {
		t.Fatalf("expected cubepod_warmpool_ready 2 in metrics, got:\n%s", bodyStr)
	}

	// 3. GET /metrics (JSON format with Accept header)
	reqJSON, _ := http.NewRequest(http.MethodGet, ts.URL+"/metrics", nil)
	reqJSON.Header.Set("Accept", "application/json")
	respJSON, err := http.DefaultClient.Do(reqJSON)
	if err != nil {
		t.Fatalf("GET /metrics JSON failed: %v", err)
	}
	defer respJSON.Body.Close()
	var metricsJSON map[string]int
	_ = json.NewDecoder(respJSON.Body).Decode(&metricsJSON)
	if metricsJSON["cubepod_active_sandboxes"] != 1 ||
		metricsJSON["cubepod_paused_sandboxes"] != 1 ||
		metricsJSON["cubepod_warmpool_ready"] != 2 {
		t.Fatalf("unexpected json metrics: %v", metricsJSON)
	}
}

func TestControllerManager_BackgroundLoop(t *testing.T) {
	r := controller.NewReconciler()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Create an idle box with 1s timeout
	_, _ = r.Reconcile(ctx, "auto-reap-box", v1alpha1.PodBoxSpec{
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
		Lifecycle: v1alpha1.LifecyclePolicy{
			IdleTimeoutSeconds: 1,
		},
	})
	// Backdate activity
	past := time.Now().UTC().Add(-5 * time.Second)
	_ = r.TouchActivity("auto-reap-box", past)

	mgr := controller.NewControllerManager(r, "127.0.0.1:0", 50*time.Millisecond)

	errCh := make(chan error, 1)
	go func() {
		errCh <- mgr.Start(ctx)
	}()

	// Wait for background ticker to reap
	time.Sleep(150 * time.Millisecond)
	cancel()

	<-errCh

	status, ok := r.GetBox("auto-reap-box")
	if !ok {
		t.Fatal("box not found")
	}
	if status.Phase != v1alpha1.PodBoxPhasePaused {
		t.Fatalf("expected auto-reap-box to be Paused by background loop, got %s", status.Phase)
	}
	if status.Reason != "IdlePaused" {
		t.Fatalf("expected reason IdlePaused, got %s", status.Reason)
	}
}

func TestFilesystemVolumeMode_PVCAndPodGeneration(t *testing.T) {
	tpl := v1alpha1.PodTemplateSpec{
		Image: "ubuntu:24.04",
		Storage: v1alpha1.StorageSpec{
			StorageClassName: "nfs-storage",
			RootfsSize:       "20Gi",
			WorkspaceSize:    "50Gi",
		},
		RuntimeClassName: "",
	}
	spec := v1alpha1.PodBoxSpec{
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
	}

	// 1. BuildBlockPVCs with Filesystem mode
	rootPVC, wsPVC := controller.BuildBlockPVCs("fs-box", tpl, spec, "Filesystem")
	if rootPVC.VolumeMode != "Filesystem" {
		t.Fatalf("expected rootPVC VolumeMode 'Filesystem', got %s", rootPVC.VolumeMode)
	}
	if wsPVC.VolumeMode != "Filesystem" {
		t.Fatalf("expected wsPVC VolumeMode 'Filesystem', got %s", wsPVC.VolumeMode)
	}

	// 2. BuildBlockPVCs with ForkFrom in Filesystem mode -> DataSourcePVC suppressed
	forkSpec := v1alpha1.PodBoxSpec{
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
		ForkFrom:         &v1alpha1.ForkSource{PodBoxName: "parent-box"},
	}
	rootForkPVC, wsForkPVC := controller.BuildBlockPVCs("fork-box", tpl, forkSpec, "Filesystem")
	if rootForkPVC.DataSourcePVC != "" || wsForkPVC.DataSourcePVC != "" {
		t.Fatalf("expected empty DataSourcePVC in Filesystem mode, got root=%q ws=%q", rootForkPVC.DataSourcePVC, wsForkPVC.DataSourcePVC)
	}

	// 3. BuildKataPod with Filesystem mode and empty RuntimeClassName
	status := v1alpha1.PodBoxStatus{
		PodName:          "fs-box-kata-pod",
		RootfsPVCName:    rootPVC.Name,
		WorkspacePVCName: wsPVC.Name,
	}
	pod := controller.BuildKataPod("fs-box", tpl, spec, status, "Filesystem")
	if pod.RuntimeClassName != "" {
		t.Fatalf("expected empty RuntimeClassName, got %q", pod.RuntimeClassName)
	}

	// Main sandbox container should have VolumeMounts for rootfs and workspace, and no VolumeDevices
	if len(pod.Containers) == 0 {
		t.Fatal("expected at least one container in pod")
	}
	mainC := pod.Containers[0]
	if len(mainC.VolumeDevices) != 0 {
		t.Fatalf("expected 0 volume devices in Filesystem mode, got %d", len(mainC.VolumeDevices))
	}
	var foundRootfsMount, foundWorkspaceMount, foundSkipPivot bool
	for _, vm := range mainC.VolumeMounts {
		if vm.MountPath == "/mnt/cubepod/rootfs" {
			foundRootfsMount = true
		}
		if vm.MountPath == "/workspace" {
			foundWorkspaceMount = true
		}
	}
	if !foundRootfsMount || !foundWorkspaceMount {
		t.Fatalf("expected /mnt/cubepod/rootfs and /workspace in VolumeMounts, got %+v", mainC.VolumeMounts)
	}
	for _, env := range mainC.Env {
		if env.Name == "CUBEPOD_SKIP_PIVOT" && env.Value == "1" {
			foundSkipPivot = true
		}
	}
	if !foundSkipPivot {
		t.Fatal("expected CUBEPOD_SKIP_PIVOT=1 when RuntimeClassName is empty")
	}

	// 4. Test EnsurePod omits runtimeClassName in JSON payload when empty
	var capturedPodPayload map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			_ = json.NewDecoder(r.Body).Decode(&capturedPodPayload)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"metadata": map[string]any{"name": "fs-box-kata-pod"},
				"status":   map[string]any{"podIP": "10.244.10.15"},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer ts.Close()

	client := controller.NewRESTKubeClient(ts.URL, "cubepod-workloads", "test-token", ts.Client())
	ip, err := client.EnsurePod(context.Background(), pod)
	if err != nil {
		t.Fatalf("EnsurePod failed: %v", err)
	}
	if ip != "10.244.10.15" {
		t.Fatalf("expected podIP 10.244.10.15, got %s", ip)
	}

	specMap, ok := capturedPodPayload["spec"].(map[string]any)
	if !ok {
		t.Fatalf("invalid spec in captured payload: %v", capturedPodPayload)
	}
	if _, exists := specMap["runtimeClassName"]; exists {
		t.Fatalf("runtimeClassName must be omitted when empty, got %v", specMap["runtimeClassName"])
	}
}

func TestReconciler_DeleteBox(t *testing.T) {
	mock, ts := newMockK8sServer()
	defer ts.Close()

	client := controller.NewRESTKubeClient(ts.URL, "cubepod-workloads", "test-token", ts.Client())
	r := controller.NewReconciler(
		controller.WithKubeClient(client),
		controller.WithNamespace("cubepod-workloads"),
	)
	ctx := context.Background()

	// 1. Ephemeral sandbox (VolumeKey == "") with deleteVolumes=false deletes both PVCs.
	ephemeralSpec := v1alpha1.PodBoxSpec{
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
	}
	if _, err := r.Reconcile(ctx, "box-ephemeral", ephemeralSpec); err != nil {
		t.Fatalf("reconcile ephemeral failed: %v", err)
	}
	if err := r.DeleteBox(ctx, "box-ephemeral", false); err != nil {
		t.Fatalf("DeleteBox(ephemeral, deleteVolumes=false) failed: %v", err)
	}
	if _, exists := r.GetBox("box-ephemeral"); exists {
		t.Fatal("expected box-ephemeral to be removed from reconciler")
	}

	mock.mu.RLock()
	var ephPodDeleted, ephRootDeleted, ephWsDeleted bool
	for _, p := range mock.deletedPods {
		if p == "box-ephemeral" {
			ephPodDeleted = true
		}
	}
	for _, p := range mock.deletedPVCs {
		if p == "box-ephemeral-rootfs-pvc" {
			ephRootDeleted = true
		}
		if p == "box-ephemeral-workspace-pvc" {
			ephWsDeleted = true
		}
	}
	mock.mu.RUnlock()
	if !ephPodDeleted {
		t.Fatal("expected box-ephemeral to be deleted")
	}
	if !ephRootDeleted || !ephWsDeleted {
		t.Fatalf("expected both PVCs deleted for ephemeral sandbox with deleteVolumes=false, got deletedPVCs: %v", mock.deletedPVCs)
	}

	// 2. Persistent VolumeKey sandbox with deleteVolumes=false retains workspace-pvc and deletes rootfs-pvc.
	persistSpec := v1alpha1.PodBoxSpec{
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
		VolumeKey:        "persist-ws",
	}
	if _, err := r.Reconcile(ctx, "box-keep-pvc", persistSpec); err != nil {
		t.Fatalf("reconcile failed: %v", err)
	}

	if err := r.DeleteBox(ctx, "box-keep-pvc", false); err != nil {
		t.Fatalf("DeleteBox(deleteVolumes=false) failed: %v", err)
	}

	if _, exists := r.GetBox("box-keep-pvc"); exists {
		t.Fatal("expected box-keep-pvc to be removed from reconciler")
	}

	mock.mu.RLock()
	var podDeleted, keepRootDeleted bool
	for _, p := range mock.deletedPods {
		if p == "box-keep-pvc" {
			podDeleted = true
			break
		}
	}
	if !podDeleted {
		t.Fatal("expected box-keep-pvc to be deleted")
	}
	for _, p := range mock.deletedPVCs {
		if p == "box-keep-pvc-rootfs-pvc" {
			keepRootDeleted = true
		}
		if p == "persist-ws-workspace-pvc" || p == "box-keep-pvc-workspace-pvc" {
			t.Fatalf("workspace PVC %s should not have been deleted when deleteVolumes=false", p)
		}
	}
	mock.mu.RUnlock()
	if !keepRootDeleted {
		t.Fatalf("expected box-keep-pvc-rootfs-pvc to be deleted when deleteVolumes=false, got deletedPVCs: %v", mock.deletedPVCs)
	}

	// 3. Persistent VolumeKey sandbox with deleteVolumes=true deletes both PVCs.
	if _, err := r.Reconcile(ctx, "box-delete-pvc", persistSpec); err != nil {
		t.Fatalf("reconcile failed: %v", err)
	}

	if err := r.DeleteBox(ctx, "box-delete-pvc", true); err != nil {
		t.Fatalf("DeleteBox(deleteVolumes=true) failed: %v", err)
	}

	mock.mu.RLock()
	var rootPVCDeleted, wsPVCDeleted bool
	for _, p := range mock.deletedPVCs {
		if p == "box-delete-pvc-rootfs-pvc" {
			rootPVCDeleted = true
		}
		if p == "persist-ws-workspace-pvc" {
			wsPVCDeleted = true
		}
	}
	mock.mu.RUnlock()

	if !rootPVCDeleted || !wsPVCDeleted {
		t.Fatalf("expected both PVCs deleted when deleteVolumes=true, got deletedPVCs: %v", mock.deletedPVCs)
	}
}

func TestKubeconfigParsing(t *testing.T) {
	dummyCA := base64.StdEncoding.EncodeToString([]byte("-----BEGIN CERTIFICATE-----\nCA-DATA\n-----END CERTIFICATE-----"))
	dummyCert := base64.StdEncoding.EncodeToString([]byte("-----BEGIN CERTIFICATE-----\nCLIENT-CERT\n-----END CERTIFICATE-----"))
	dummyKey := base64.StdEncoding.EncodeToString([]byte("-----BEGIN RSA PRIVATE KEY-----\nCLIENT-KEY\n-----END RSA PRIVATE KEY-----"))

	kubeconfigYAML := fmt.Sprintf(`apiVersion: v1
clusters:
- cluster:
    certificate-authority-data: %s
    insecure-skip-tls-verify: true
    server: "https://192.168.1.207:6443"
  name: test-cluster
contexts:
- context:
    cluster: test-cluster
    namespace: test-workloads
    user: test-user
  name: test-context
current-context: test-context
kind: Config
preferences: {}
users:
- name: test-user
  user:
    client-certificate-data: %s
    client-key-data: %s
    token: "test-secret-token"
`, dummyCA, dummyCert, dummyKey)

	info, err := controller.ParseKubeconfig([]byte(kubeconfigYAML))
	if err != nil {
		t.Fatalf("ParseKubeconfig failed: %v", err)
	}

	if info.Server != "https://192.168.1.207:6443" {
		t.Fatalf("expected server https://192.168.1.207:6443, got %s", info.Server)
	}
	if info.Namespace != "test-workloads" {
		t.Fatalf("expected namespace test-workloads, got %s", info.Namespace)
	}
	if info.Token != "test-secret-token" {
		t.Fatalf("expected token test-secret-token, got %s", info.Token)
	}
	if !info.InsecureSkipTLSVerify {
		t.Fatal("expected InsecureSkipTLSVerify to be true")
	}
	if !strings.Contains(string(info.CACertificateData), "CA-DATA") {
		t.Fatalf("unexpected CACertificateData: %s", string(info.CACertificateData))
	}
	if !strings.Contains(string(info.ClientCertificateData), "CLIENT-CERT") {
		t.Fatalf("unexpected ClientCertificateData: %s", string(info.ClientCertificateData))
	}
	if !strings.Contains(string(info.ClientKeyData), "CLIENT-KEY") {
		t.Fatalf("unexpected ClientKeyData: %s", string(info.ClientKeyData))
	}

	// Verify NewRESTKubeClientWithConfig creates client
	cfg := controller.RESTKubeClientConfig{
		APIServerURL:   info.Server,
		Namespace:      info.Namespace,
		BearerToken:    info.Token,
		InsecureTLS:    info.InsecureSkipTLSVerify,
		WaitForRunning: true,
		PollInterval:   100 * time.Millisecond,
		PollTimeout:    5 * time.Second,
	}
	client, err := controller.NewRESTKubeClientWithConfig(cfg)
	if err != nil {
		t.Fatalf("NewRESTKubeClientWithConfig failed: %v", err)
	}
	if !client.WaitForRunning() {
		t.Fatal("expected WaitForRunning to be true")
	}

	// Verify NewRESTKubeClientFromKubeconfig with token-based kubeconfig
	tokenInfo := &controller.KubeconfigInfo{
		Server:    info.Server,
		Namespace: info.Namespace,
		Token:     info.Token,
	}
	clientFromKubeconfig, err := controller.NewRESTKubeClientFromKubeconfig(tokenInfo)
	if err != nil {
		t.Fatalf("NewRESTKubeClientFromKubeconfig failed: %v", err)
	}
	if clientFromKubeconfig == nil {
		t.Fatal("expected non-nil client from NewRESTKubeClientFromKubeconfig")
	}
}

func TestWaitForRunning_Polling(t *testing.T) {
	var pollCount int
	var mu sync.Mutex

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"metadata": map[string]any{"name": "poll-pod"},
				"status":   map[string]any{"phase": "Pending"},
			})
			return
		}

		if r.Method == http.MethodGet {
			pollCount++
			if pollCount < 3 {
				// Still Pending or ContainerCreating without IP
				w.WriteHeader(http.StatusOK)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "poll-pod"},
					"status": map[string]any{
						"phase": "Pending",
						"podIP": "",
					},
				})
				return
			}

			// Pod is Running and has an IP!
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"metadata": map[string]any{"name": "poll-pod"},
				"status": map[string]any{
					"phase": "Running",
					"podIP": "10.244.5.99",
				},
			})
			return
		}

		http.NotFound(w, r)
	}))
	defer ts.Close()

	client := controller.NewRESTKubeClient(
		ts.URL,
		"cubepod-workloads",
		"poll-token",
		ts.Client(),
		controller.WithWaitForRunning(true),
		controller.WithPollInterval(20*time.Millisecond),
		controller.WithPollTimeout(2*time.Second),
	)

	pod := controller.PodManifest{
		Name:             "poll-pod",
		RuntimeClassName: "kata-qemu",
		Containers: []controller.ContainerManifest{
			{Name: "sandbox", Image: "ubuntu:24.04"},
		},
	}

	ip, err := client.EnsurePod(context.Background(), pod)
	if err != nil {
		t.Fatalf("EnsurePod with WaitForRunning failed: %v", err)
	}

	if ip != "10.244.5.99" {
		t.Fatalf("expected podIP 10.244.5.99, got %s", ip)
	}

	mu.Lock()
	count := pollCount
	mu.Unlock()

	if count < 3 {
		t.Fatalf("expected at least 3 polls before reaching Running phase, got %d", count)
	}
}

func TestRESTKubeClient_ClaimPod_CAS(t *testing.T) {
	var receivedMethod string
	var receivedPath string
	var receivedContentType string
	var receivedAuth string
	var receivedBody []byte

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedMethod = r.Method
		receivedPath = r.URL.Path
		receivedContentType = r.Header.Get("Content-Type")
		receivedAuth = r.Header.Get("Authorization")
		receivedBody, _ = io.ReadAll(r.Body)

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer ts.Close()

	client := controller.NewRESTKubeClient(ts.URL, "cubepod-workloads", "test-token", ts.Client())

	err := client.ClaimPod(context.Background(), "cubepod-workloads", "pod-xyz", "test-box")
	if err != nil {
		t.Fatalf("ClaimPod failed: %v", err)
	}

	if receivedMethod != http.MethodPatch {
		t.Errorf("expected PATCH method, got %s", receivedMethod)
	}
	if receivedPath != "/api/v1/namespaces/cubepod-workloads/pods/pod-xyz" {
		t.Errorf("expected path /api/v1/namespaces/cubepod-workloads/pods/pod-xyz, got %s", receivedPath)
	}
	if receivedContentType != "application/json-patch+json" {
		t.Errorf("expected Content-Type application/json-patch+json, got %s", receivedContentType)
	}
	if receivedAuth != "Bearer test-token" {
		t.Errorf("expected Authorization Bearer test-token, got %s", receivedAuth)
	}

	var ops []map[string]any
	if err := json.Unmarshal(receivedBody, &ops); err != nil {
		t.Fatalf("failed to unmarshal JSON Patch array: %v", err)
	}
	if len(ops) != 3 {
		t.Fatalf("expected 3 patch ops, got %d", len(ops))
	}
	// Verify test op
	if ops[0]["op"] != "test" || ops[0]["path"] != "/metadata/labels/cubepod.io~1claimed" || ops[0]["value"] != "false" {
		t.Errorf("unexpected op 0: %+v", ops[0])
	}
	// Verify replace op
	if ops[1]["op"] != "replace" || ops[1]["path"] != "/metadata/labels/cubepod.io~1claimed" || ops[1]["value"] != "true" {
		t.Errorf("unexpected op 1: %+v", ops[1])
	}
	// Verify add op
	if ops[2]["op"] != "add" || ops[2]["path"] != "/metadata/labels/cubepod.io~1claimed-by" || ops[2]["value"] != "test-box" {
		t.Errorf("unexpected op 2: %+v", ops[2])
	}
}

func TestRESTKubeClient_PatchPodLabels(t *testing.T) {
	var receivedMethod string
	var receivedPath string
	var receivedContentType string
	var receivedAuth string
	var receivedBody []byte

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedMethod = r.Method
		receivedPath = r.URL.Path
		receivedContentType = r.Header.Get("Content-Type")
		receivedAuth = r.Header.Get("Authorization")
		receivedBody, _ = io.ReadAll(r.Body)

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer ts.Close()

	client := controller.NewRESTKubeClient(ts.URL, "cubepod-workloads", "test-token", ts.Client())
	labels := map[string]string{
		"app": "worker",
	}

	err := client.PatchPodLabels(context.Background(), "cubepod-workloads", "pod-xyz", labels)
	if err != nil {
		t.Fatalf("PatchPodLabels failed: %v", err)
	}

	if receivedMethod != http.MethodPatch {
		t.Errorf("expected PATCH method, got %s", receivedMethod)
	}
	if receivedPath != "/api/v1/namespaces/cubepod-workloads/pods/pod-xyz" {
		t.Errorf("expected path /api/v1/namespaces/cubepod-workloads/pods/pod-xyz, got %s", receivedPath)
	}
	if receivedContentType != "application/strategic-merge-patch+json" {
		t.Errorf("expected Content-Type application/strategic-merge-patch+json, got %s", receivedContentType)
	}
	if receivedAuth != "Bearer test-token" {
		t.Errorf("expected Authorization Bearer test-token, got %s", receivedAuth)
	}

	var parsed struct {
		Metadata struct {
			Labels map[string]string `json:"labels"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(receivedBody, &parsed); err != nil {
		t.Fatalf("failed to unmarshal request body: %v", err)
	}
	if parsed.Metadata.Labels["app"] != "worker" {
		t.Errorf("unexpected patched labels: %+v", parsed.Metadata.Labels)
	}
}

func TestMemoryKubeClient_ListPods(t *testing.T) {
	ctx := context.Background()
	memKube := controller.NewMemoryKubeClient()

	pod1 := controller.PodManifest{
		Name:      "pod-alpha",
		Namespace: "cubepod-workloads",
		Labels: map[string]string{
			"app":                 "cubepod",
			"cubepod.io/warmpool": "pool-a",
			"cubepod.io/claimed":  "false",
		},
	}
	pod2 := controller.PodManifest{
		Name:      "pod-beta",
		Namespace: "cubepod-workloads",
		Labels: map[string]string{
			"app":                 "cubepod",
			"cubepod.io/warmpool": "pool-a",
			"cubepod.io/claimed":  "true",
		},
	}
	pod3 := controller.PodManifest{
		Name:      "pod-gamma",
		Namespace: "cubepod-workloads",
		Labels: map[string]string{
			"app":                 "cubepod",
			"cubepod.io/warmpool": "pool-b",
		},
	}
	podOtherNs := controller.PodManifest{
		Name:      "pod-other",
		Namespace: "other-ns",
		Labels: map[string]string{
			"cubepod.io/warmpool": "pool-a",
		},
	}

	_, _ = memKube.EnsurePod(ctx, pod1)
	_, _ = memKube.EnsurePod(ctx, pod2)
	_, _ = memKube.EnsurePod(ctx, pod3)
	_, _ = memKube.EnsurePod(ctx, podOtherNs)

	// Filter by pool-a in cubepod-workloads
	pods, err := memKube.ListPods(ctx, "cubepod-workloads", "cubepod.io/warmpool=pool-a")
	if err != nil {
		t.Fatalf("ListPods failed: %v", err)
	}
	if len(pods) != 2 {
		t.Fatalf("expected 2 pods for pool-a, got %d", len(pods))
	}

	// Filter by pool-a unclaimed
	pods, err = memKube.ListPods(ctx, "cubepod-workloads", "cubepod.io/warmpool=pool-a,cubepod.io/claimed=false")
	if err != nil {
		t.Fatalf("ListPods failed: %v", err)
	}
	if len(pods) != 1 || pods[0].Name != "pod-alpha" {
		t.Fatalf("expected pod-alpha, got %+v", pods)
	}

	// Filter across all namespaces
	pods, err = memKube.ListPods(ctx, "", "cubepod.io/warmpool=pool-a")
	if err != nil {
		t.Fatalf("ListPods failed: %v", err)
	}
	if len(pods) != 3 {
		t.Fatalf("expected 3 pods across all namespaces for pool-a, got %d", len(pods))
	}

	// AllPods helper
	all := memKube.AllPods()
	if len(all) != 4 {
		t.Fatalf("expected 4 pods total, got %d", len(all))
	}
}

func TestRESTKubeClient_ListPods(t *testing.T) {
	_, ts := newMockK8sServer()
	defer ts.Close()

	client := controller.NewRESTKubeClient(ts.URL, "cubepod-workloads", "test-token", ts.Client())
	ctx := context.Background()

	pod1 := controller.PodManifest{
		Name:      "rest-pod-1",
		Namespace: "cubepod-workloads",
		Labels: map[string]string{
			"cubepod.io/warmpool": "pool-x",
			"cubepod.io/claimed":  "false",
		},
	}
	pod2 := controller.PodManifest{
		Name:      "rest-pod-2",
		Namespace: "cubepod-workloads",
		Labels: map[string]string{
			"cubepod.io/warmpool": "pool-x",
			"cubepod.io/claimed":  "true",
		},
	}
	pod3 := controller.PodManifest{
		Name:      "rest-pod-3",
		Namespace: "cubepod-workloads",
		Labels: map[string]string{
			"cubepod.io/warmpool": "pool-y",
		},
	}

	_, _ = client.EnsurePod(ctx, pod1)
	_, _ = client.EnsurePod(ctx, pod2)
	_, _ = client.EnsurePod(ctx, pod3)

	// List with selector pool-x
	pods, err := client.ListPods(ctx, "cubepod-workloads", "cubepod.io/warmpool=pool-x")
	if err != nil {
		t.Fatalf("ListPods failed: %v", err)
	}
	if len(pods) != 2 {
		t.Fatalf("expected 2 pods matching pool-x, got %d", len(pods))
	}

	// List with empty selector (all pods in ns)
	all, err := client.ListPods(ctx, "cubepod-workloads", "")
	if err != nil {
		t.Fatalf("ListPods empty selector failed: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("expected 3 pods total, got %d", len(all))
	}
}

func TestRESTKubeClient_WaitForPodRunning_WaitsForReadyCondition(t *testing.T) {
	var getCalls int
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/namespaces/cubepod-workloads/pods":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"status": map[string]any{"phase": "Pending"}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/cubepod-workloads/pods/ready-check-pod":
			getCalls++
			readyStatus := "False"
			if getCalls >= 3 {
				readyStatus = "True"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": map[string]any{
					"phase": "Running",
					"podIP": "10.1.2.3",
					"conditions": []map[string]any{
						{"type": "Ready", "status": readyStatus},
					},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/cubepod-workloads/pods":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{
						"metadata": map[string]any{"name": "warm-ready"},
						"status": map[string]any{
							"phase":      "Running",
							"podIP":      "10.1.2.10",
							"conditions": []map[string]any{{"type": "Ready", "status": "True"}},
						},
					},
					{
						"metadata": map[string]any{"name": "warm-not-ready"},
						"status": map[string]any{
							"phase":      "Running",
							"podIP":      "10.1.2.11",
							"conditions": []map[string]any{{"type": "Ready", "status": "False"}},
						},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()

	client := controller.NewRESTKubeClient(
		ts.URL,
		"cubepod-workloads",
		"test-token",
		ts.Client(),
		controller.WithWaitForRunning(true),
		controller.WithPollInterval(5*time.Millisecond),
		controller.WithPollTimeout(2*time.Second),
	)
	ip, err := client.EnsurePod(context.Background(), controller.PodManifest{
		Name:      "ready-check-pod",
		Namespace: "cubepod-workloads",
	})
	if err != nil {
		t.Fatalf("EnsurePod failed: %v", err)
	}
	if ip != "10.1.2.3" {
		t.Fatalf("ip = %q; want 10.1.2.3", ip)
	}
	if getCalls < 3 {
		t.Fatalf("expected waitForPodRunning to poll until Ready=True (>=3 calls), got %d", getCalls)
	}

	pods, err := client.ListPods(context.Background(), "cubepod-workloads", "")
	if err != nil {
		t.Fatalf("ListPods failed: %v", err)
	}
	if len(pods) != 2 {
		t.Fatalf("expected 2 pods, got %d", len(pods))
	}
	if pods[0].PodIP != "10.1.2.10" || pods[0].NotReady {
		t.Fatalf("expected warm-ready to have PodIP=10.1.2.10 and NotReady=false, got %+v", pods[0])
	}
	if pods[1].PodIP != "10.1.2.11" || !pods[1].NotReady {
		t.Fatalf("expected warm-not-ready to have PodIP=10.1.2.11 and NotReady=true, got %+v", pods[1])
	}
}

func TestRESTKubeClient_WaitForPodRunning_WatchStreamAnd410Recovery(t *testing.T) {
	var getPodCalls int
	var watchCalls int
	var mu sync.Mutex

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/namespaces/cubepod-workloads/pods":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"metadata": map[string]any{"name": "watch-pod"}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/cubepod-workloads/pods/watch-pod":
			mu.Lock()
			getPodCalls++
			gc := getPodCalls
			mu.Unlock()
			rv := "100"
			if gc > 1 {
				rv = "105"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"metadata": map[string]any{"name": "watch-pod", "resourceVersion": rv},
				"status": map[string]any{
					"phase":      "Pending",
					"conditions": []map[string]any{{"type": "Ready", "status": "False"}},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/cubepod-workloads/pods" && r.URL.Query().Get("watch") == "true":
			mu.Lock()
			watchCalls++
			wc := watchCalls
			mu.Unlock()
			rv := r.URL.Query().Get("resourceVersion")
			if wc == 1 {
				if rv != "100" {
					t.Errorf("first watch resourceVersion = %q; want 100", rv)
				}
				// Simulate 410 Gone so watch resets RV, refreshes state, and retries without polling.
				w.WriteHeader(http.StatusGone)
				return
			}
			if rv != "105" {
				t.Errorf("second watch after 410 should use refreshed resourceVersion 105, got %q", rv)
			}
			w.Header().Set("Content-Type", "application/json")
			flusher, _ := w.(http.Flusher)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"type": "MODIFIED",
				"object": map[string]any{
					"metadata": map[string]any{"name": "watch-pod", "resourceVersion": "101"},
					"status": map[string]any{
						"phase":      "Running",
						"podIP":      "10.9.8.7",
						"conditions": []map[string]any{{"type": "Ready", "status": "False"}},
					},
				},
			})
			if flusher != nil {
				flusher.Flush()
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"type": "MODIFIED",
				"object": map[string]any{
					"metadata": map[string]any{"name": "watch-pod", "resourceVersion": "102"},
					"status": map[string]any{
						"phase":      "Running",
						"podIP":      "10.9.8.7",
						"conditions": []map[string]any{{"type": "Ready", "status": "True"}},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()

	client := controller.NewRESTKubeClient(
		ts.URL,
		"cubepod-workloads",
		"test-token",
		ts.Client(),
		controller.WithWaitForRunning(true),
		controller.WithPollTimeout(2*time.Second),
	)
	ip, err := client.EnsurePod(context.Background(), controller.PodManifest{
		Name:      "watch-pod",
		Namespace: "cubepod-workloads",
	})
	if err != nil {
		t.Fatalf("EnsurePod via watch failed: %v", err)
	}
	if ip != "10.9.8.7" {
		t.Fatalf("ip = %q; want 10.9.8.7", ip)
	}
	mu.Lock()
	defer mu.Unlock()
	if watchCalls != 2 {
		t.Fatalf("watchCalls = %d; want 2", watchCalls)
	}
	if getPodCalls != 2 {
		t.Fatalf("expected 2 GET calls (initial + post-410 recovery before re-watch), got %d GETs", getPodCalls)
	}
}

func TestRESTKubeClient_WatchPods(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("watch") != "true" {
			t.Fatalf("expected watch=true query param, got %q", r.URL.RawQuery)
		}
		if r.URL.Query().Get("labelSelector") != "app=cubepod" {
			t.Fatalf("expected labelSelector=app=cubepod, got %q", r.URL.Query().Get("labelSelector"))
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"type": "ADDED",
			"object": map[string]any{
				"metadata": map[string]any{"name": "p1", "namespace": "cubepod-workloads", "resourceVersion": "55"},
				"status":   map[string]any{"phase": "Running", "podIP": "10.0.0.1", "conditions": []map[string]any{{"type": "Ready", "status": "True"}}},
			},
		})
		_ = json.NewEncoder(w).Encode(map[string]any{
			"type": "BOOKMARK",
			"object": map[string]any{
				"metadata": map[string]any{"resourceVersion": "56"},
			},
		})
		_ = json.NewEncoder(w).Encode(map[string]any{
			"type": "DELETED",
			"object": map[string]any{
				"metadata": map[string]any{"name": "p1", "namespace": "cubepod-workloads", "resourceVersion": "57"},
			},
		})
	}))
	defer ts.Close()

	client := controller.NewRESTKubeClient(ts.URL, "cubepod-workloads", "", ts.Client())
	var events []string
	nextRV, err := client.WatchPods(context.Background(), "cubepod-workloads", "app=cubepod", "50", func(evType string, pod controller.PodManifest) {
		events = append(events, fmt.Sprintf("%s:%s:%s:%v", evType, pod.Name, pod.PodIP, pod.NotReady))
	})
	if err != nil {
		t.Fatalf("WatchPods failed: %v", err)
	}
	if nextRV != "57" {
		t.Fatalf("nextRV = %q; want 57", nextRV)
	}
	if len(events) != 2 || events[0] != "ADDED:p1:10.0.0.1:false" || events[1] != "DELETED:p1::false" {
		t.Fatalf("unexpected events: %v", events)
	}
}

func TestRESTKubeClient_UpsertPodBox_ResourceVersionFastPath(t *testing.T) {
	var calls []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/apis/cubepod.io/v1alpha1/namespaces/cubepod-workloads/podboxes/box-fast":
			var box v1alpha1.PodBox
			if err := json.NewDecoder(r.Body).Decode(&box); err != nil {
				t.Fatalf("decode PUT body: %v", err)
			}
			box.Metadata.ResourceVersion = "42"
			_ = json.NewEncoder(w).Encode(box)
		case r.Method == http.MethodPut && r.URL.Path == "/apis/cubepod.io/v1alpha1/namespaces/cubepod-workloads/podboxes/box-fast/status":
			var box v1alpha1.PodBox
			if err := json.NewDecoder(r.Body).Decode(&box); err != nil {
				t.Fatalf("decode status PUT body: %v", err)
			}
			if box.Metadata.ResourceVersion != "42" {
				t.Errorf("status PUT ResourceVersion = %q; want 42", box.Metadata.ResourceVersion)
			}
			_ = json.NewEncoder(w).Encode(box)
		default:
			t.Errorf("unexpected request %s %s (fast path should not POST or GET)", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()

	client := controller.NewRESTKubeClient(ts.URL, "cubepod-workloads", "", ts.Client())
	err := client.UpsertPodBox(context.Background(), v1alpha1.PodBox{
		Metadata: v1alpha1.ObjectMeta{
			Name:            "box-fast",
			Namespace:       "cubepod-workloads",
			ResourceVersion: "41",
		},
		Spec: v1alpha1.PodBoxSpec{TemplateRef: "ubuntu:24.04"},
	})
	if err != nil {
		t.Fatalf("UpsertPodBox fast path failed: %v", err)
	}
	if len(calls) != 2 {
		t.Fatalf("expected exactly 2 HTTP calls (PUT + PUT /status), got %v", calls)
	}
}

func TestRESTKubeClient_DirectPodHealthFastPath(t *testing.T) {
	var healthHits int
	var mu sync.Mutex
	poddSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			mu.Lock()
			healthHits++
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer poddSrv.Close()
	poddAddr := strings.TrimPrefix(poddSrv.URL, "http://")

	var serializedPod map[string]any
	kubeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/namespaces/cubepod-workloads/pods":
			_ = json.NewDecoder(r.Body).Decode(&serializedPod)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"metadata": map[string]any{"name": "fast-pod"}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/cubepod-workloads/pods/fast-pod":
			// Kubelet has NOT set Ready=True yet, but Pod is Running with PodIP and egress is Running.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"metadata": map[string]any{"name": "fast-pod", "resourceVersion": "10"},
				"status": map[string]any{
					"phase":      "Running",
					"podIP":      poddAddr,
					"conditions": []map[string]any{{"type": "Ready", "status": "False"}},
					"containerStatuses": []map[string]any{
						{"name": "sandbox", "ready": false, "state": map[string]any{"running": map[string]any{"startedAt": "2026-11-25T00:00:00Z"}}},
						{"name": "egress", "ready": true, "state": map[string]any{"running": map[string]any{"startedAt": "2026-11-25T00:00:00Z"}}},
					},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/cubepod-workloads/pods" && r.URL.Query().Get("watch") == "true":
			// Hold watch open without ever sending Ready=True; direct health must unblock EnsurePod.
			w.Header().Set("Content-Type", "application/json")
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			<-r.Context().Done()
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer kubeSrv.Close()

	client := controller.NewRESTKubeClient(
		kubeSrv.URL,
		"cubepod-workloads",
		"",
		kubeSrv.Client(),
		controller.WithWaitForRunning(true),
		controller.WithDirectPodHealth(true),
		controller.WithDirectPodHealthClient(poddSrv.Client()),
		controller.WithPollTimeout(3*time.Second),
	)

	start := time.Now()
	ip, err := client.EnsurePod(context.Background(), controller.PodManifest{
		Name:      "fast-pod",
		Namespace: "cubepod-workloads",
		Containers: []controller.ContainerManifest{
			{Name: "sandbox", Image: "ubuntu:24.04"},
			{Name: "egress", Image: "cubepod-egress:v0.8.0"},
		},
		Volumes: []controller.VolumeManifest{
			{Name: "cubepod-bin", HostPath: "/var/lib/cubepod/bin/active", HostPathType: "Directory"},
		},
	})
	if err != nil {
		t.Fatalf("EnsurePod direct health fast-path failed: %v", err)
	}
	if ip != poddAddr {
		t.Fatalf("ip = %q; want %q", ip, poddAddr)
	}
	if time.Since(start) > 1500*time.Millisecond {
		t.Fatalf("expected direct health fast-path to return quickly, took %v", time.Since(start))
	}
	mu.Lock()
	hits := healthHits
	mu.Unlock()
	if hits == 0 {
		t.Fatalf("expected direct /health probe to be hit")
	}

	// Verify hostPath volume serialization in toCoreV1Pod.
	specMap, _ := serializedPod["spec"].(map[string]any)
	vols, _ := specMap["volumes"].([]any)
	if len(vols) != 1 {
		t.Fatalf("expected 1 serialized volume, got %v", vols)
	}
	hp, _ := vols[0].(map[string]any)["hostPath"].(map[string]any)
	if hp["path"] != "/var/lib/cubepod/bin/active" || hp["type"] != "Directory" {
		t.Fatalf("unexpected serialized hostPath: %v", hp)
	}
}

func TestRESTKubeClient_DirectPodHealthSkippedForWarmStandby(t *testing.T) {
	var healthHits int
	var mu sync.Mutex
	poddSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		healthHits++
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer poddSrv.Close()
	poddAddr := strings.TrimPrefix(poddSrv.URL, "http://")

	var getCalls int
	kubeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/namespaces/cubepod-workloads/pods":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"metadata": map[string]any{"name": "warm-pod"}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/cubepod-workloads/pods/warm-pod":
			getCalls++
			readyStatus := "False"
			if getCalls >= 2 {
				readyStatus = "True"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"metadata": map[string]any{"name": "warm-pod", "resourceVersion": "20"},
				"status": map[string]any{
					"phase":      "Running",
					"podIP":      poddAddr,
					"conditions": []map[string]any{{"type": "Ready", "status": readyStatus}},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer kubeSrv.Close()

	client := controller.NewRESTKubeClient(
		kubeSrv.URL,
		"cubepod-workloads",
		"",
		kubeSrv.Client(),
		controller.WithWaitForRunning(true),
		controller.WithDirectPodHealth(true),
		controller.WithDirectPodHealthClient(poddSrv.Client()),
		controller.WithPollInterval(10*time.Millisecond),
		controller.WithPollTimeout(2*time.Second),
	)

	ip, err := client.EnsurePod(context.Background(), controller.PodManifest{
		Name:      "warm-pod",
		Namespace: "cubepod-workloads",
		Labels:    map[string]string{"cubepod.io/claimed": "false"},
	})
	if err != nil {
		t.Fatalf("EnsurePod warm standby failed: %v", err)
	}
	if ip != poddAddr {
		t.Fatalf("ip = %q; want %q", ip, poddAddr)
	}
	mu.Lock()
	hits := healthHits
	mu.Unlock()
	if hits != 0 {
		t.Fatalf("warm standby pod should wait for Kubelet Ready=True, not direct /health (hits=%d)", hits)
	}
}

func TestRESTKubeClient_GetPodStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/namespaces/cubepod-workloads/pods/pod-ok":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"metadata": map[string]any{"name": "pod-ok"},
				"status": map[string]any{
					"phase": "Running",
					"podIP": "10.1.39.184",
				},
			})
		case "/api/v1/namespaces/cubepod-workloads/pods/pod-missing":
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("apiserver error"))
		}
	}))
	defer srv.Close()

	client := controller.NewRESTKubeClient(srv.URL, "token", "cubepod-workloads", srv.Client())

	ip, phase, err := client.GetPodStatus(context.Background(), "cubepod-workloads", "pod-ok")
	if err != nil {
		t.Fatalf("GetPodStatus(pod-ok): %v", err)
	}
	if ip != "10.1.39.184" || phase != "Running" {
		t.Fatalf("GetPodStatus(pod-ok) = (%q, %q); want (10.1.39.184, Running)", ip, phase)
	}

	if _, _, err := client.GetPodStatus(context.Background(), "cubepod-workloads", "pod-missing"); !errors.Is(err, controller.ErrPodNotFound) {
		t.Fatalf("GetPodStatus(pod-missing) err = %v; want ErrPodNotFound", err)
	}

	if _, _, err := client.GetPodStatus(context.Background(), "cubepod-workloads", "pod-err"); err == nil {
		t.Fatal("expected error for 500 response")
	}
}

func TestRESTKubeClient_UpdatePodBoxStatus(t *testing.T) {
	var mainPutHits int
	var statusPutHits int
	var conflictOnce bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/apis/cubepod.io/v1alpha1/namespaces/cubepod-workloads/podboxes/box-status-only":
			mainPutHits++
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPut && r.URL.Path == "/apis/cubepod.io/v1alpha1/namespaces/cubepod-workloads/podboxes/box-status-only/status":
			statusPutHits++
			if conflictOnce {
				conflictOnce = false
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte("resourceVersion conflict"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := controller.NewRESTKubeClient(srv.URL, "token", "cubepod-workloads", srv.Client())
	box := v1alpha1.PodBox{
		Metadata: v1alpha1.ObjectMeta{
			Name:            "box-status-only",
			Namespace:       "cubepod-workloads",
			ResourceVersion: "42",
		},
		Status: v1alpha1.PodBoxStatus{
			Phase:   v1alpha1.PodBoxPhaseRunning,
			PodName: "box-status-only",
			PodIP:   "10.1.39.184",
		},
	}

	if err := client.UpdatePodBoxStatus(context.Background(), box); err != nil {
		t.Fatalf("UpdatePodBoxStatus 200: %v", err)
	}
	if mainPutHits != 0 || statusPutHits != 1 {
		t.Fatalf("hits main=%d status=%d; want main=0 status=1", mainPutHits, statusPutHits)
	}

	conflictOnce = true
	if err := client.UpdatePodBoxStatus(context.Background(), box); !errors.Is(err, controller.ErrCASConflict) {
		t.Fatalf("UpdatePodBoxStatus 409 err = %v; want ErrCASConflict", err)
	}
	if mainPutHits != 0 {
		t.Fatalf("UpdatePodBoxStatus must never PUT main object on 409 (mainPutHits=%d)", mainPutHits)
	}
}
