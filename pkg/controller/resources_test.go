package controller_test

import (
	"context"
	"testing"

	"github.com/cubeplexai/cubepod/api/v1alpha1"
	"github.com/cubeplexai/cubepod/pkg/controller"
)

func sandboxContainerResources(t *testing.T, pod controller.PodManifest) v1alpha1.ResourceRequirements {
	t.Helper()
	for _, c := range pod.Containers {
		if c.Name == "sandbox" {
			return c.Resources
		}
	}
	t.Fatalf("sandbox container not found in pod %s", pod.Name)
	return v1alpha1.ResourceRequirements{}
}

func TestReconciler_PreservesExplicitPodTemplateMemoryLimitWhenMemoryMBUnset(t *testing.T) {
	ctx := context.Background()
	memKube := controller.NewMemoryKubeClient()

	// Simulates a K8s PodTemplate applied with explicit resources.memoryLimit: 4Gi
	// and unset E2B numeric fields (cpuCount: 0, memoryMB: 0).
	tplObj := v1alpha1.PodTemplate{
		Metadata: v1alpha1.ObjectMeta{
			Name:      "cubeplex-ubuntu24-desktop",
			Namespace: "cubepod-workloads",
		},
		Spec: v1alpha1.PodTemplateSpec{
			Image:            "hub.example.com/cubeplex-sandbox:24.04",
			RuntimeClassName: "kata-clh",
			Resources: v1alpha1.ResourceRequirements{
				CPURequest:    "500m",
				CPULimit:      "2",
				MemoryRequest: "1Gi",
				MemoryLimit:   "4Gi",
			},
			Storage: v1alpha1.StorageSpec{
				StorageClassName: "longhorn-v2-block-thin",
				RootfsSize:       "10Gi",
				WorkspaceSize:    "20Gi",
			},
		},
		Status: v1alpha1.PodTemplateStatus{
			TemplateID:  "tpl_cubeplex-ubuntu24-desktop",
			BuildStatus: v1alpha1.BuildStatusReady,
			ReadyImage:  "hub.example.com/cubeplex-sandbox:24.04",
		},
	}
	if err := memKube.CreatePodTemplate(ctx, tplObj); err != nil {
		t.Fatalf("CreatePodTemplate failed: %v", err)
	}

	r := controller.NewReconciler(
		controller.WithKubeClient(memKube),
		controller.WithE2BTemplateAPI(true),
	)
	if err := r.SyncTemplatesFromKube(ctx); err != nil {
		t.Fatalf("SyncTemplatesFromKube failed: %v", err)
	}

	resolved, err := r.ResolveTemplate("cubeplex-ubuntu24-desktop")
	if err != nil {
		t.Fatalf("ResolveTemplate failed: %v", err)
	}
	if resolved.CPUCount != 2 || resolved.MemoryMB != 4096 {
		t.Fatalf("expected resolved CPUCount=2 MemoryMB=4096, got %d / %d", resolved.CPUCount, resolved.MemoryMB)
	}

	_, err = r.Reconcile(ctx, "box-tpl-4gi", v1alpha1.PodBoxSpec{
		TemplateRef:      "cubeplex-ubuntu24-desktop",
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
	})
	if err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}

	pod, ok := memKube.GetPod("cubepod-workloads", "box-tpl-4gi")
	if !ok {
		t.Fatalf("expected pod box-tpl-4gi to exist")
	}
	res := sandboxContainerResources(t, pod)
	if res.CPULimit != "2" || res.MemoryLimit != "4Gi" {
		t.Fatalf("expected pod limits 2 / 4Gi, got %+v", res)
	}
	if res.CPURequest != "500m" || res.MemoryRequest != "1Gi" {
		t.Fatalf("expected pod requests 500m / 1Gi, got %+v", res)
	}
}

func TestReconciler_PodBoxResourcesOverrideAndClampRequests(t *testing.T) {
	ctx := context.Background()
	memKube := controller.NewMemoryKubeClient()

	r := controller.NewReconciler(
		controller.WithKubeClient(memKube),
		controller.WithE2BTemplateAPI(false),
	)
	r.RegisterTemplate("custom-tpl", v1alpha1.PodTemplateSpec{
		Image: "ubuntu:24.04",
		Resources: v1alpha1.ResourceRequirements{
			CPURequest:    "1",
			CPULimit:      "2",
			MemoryRequest: "2Gi",
			MemoryLimit:   "4Gi",
		},
	})

	// 1. Larger override: 4 CPU / 8Gi memory
	_, err := r.Reconcile(ctx, "box-large", v1alpha1.PodBoxSpec{
		TemplateRef:      "custom-tpl",
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
		Resources: &v1alpha1.ResourceRequirements{
			CPULimit:    "4",
			MemoryLimit: "8Gi",
		},
	})
	if err != nil {
		t.Fatalf("Reconcile(box-large) failed: %v", err)
	}
	largePod, ok := memKube.GetPod("cubepod-workloads", "box-large")
	if !ok {
		t.Fatal("expected pod box-large to exist")
	}
	largeRes := sandboxContainerResources(t, largePod)
	if largeRes.CPULimit != "4" || largeRes.MemoryLimit != "8Gi" {
		t.Fatalf("expected box-large limits 4 / 8Gi, got %+v", largeRes)
	}
	if largeRes.CPURequest != "1" || largeRes.MemoryRequest != "2Gi" {
		t.Fatalf("expected box-large requests preserved at 1 / 2Gi, got %+v", largeRes)
	}

	// 2. Smaller override: 500m CPU / 512Mi memory must clamp template requests (1 / 2Gi)
	_, err = r.Reconcile(ctx, "box-small", v1alpha1.PodBoxSpec{
		TemplateRef:      "custom-tpl",
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
		Resources: &v1alpha1.ResourceRequirements{
			CPULimit:    "500m",
			MemoryLimit: "512Mi",
		},
	})
	if err != nil {
		t.Fatalf("Reconcile(box-small) failed: %v", err)
	}
	smallPod, ok := memKube.GetPod("cubepod-workloads", "box-small")
	if !ok {
		t.Fatal("expected pod box-small to exist")
	}
	smallRes := sandboxContainerResources(t, smallPod)
	if smallRes.CPULimit != "500m" || smallRes.MemoryLimit != "512Mi" {
		t.Fatalf("expected box-small limits 500m / 512Mi, got %+v", smallRes)
	}
	if smallRes.CPURequest != "500m" || smallRes.MemoryRequest != "512Mi" {
		t.Fatalf("expected box-small requests clamped to 500m / 512Mi, got %+v", smallRes)
	}
}
