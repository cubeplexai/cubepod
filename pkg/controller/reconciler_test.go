package controller_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubeplexai/cubepod/api/v1alpha1"
	"github.com/cubeplexai/cubepod/pkg/controller"
	"github.com/cubeplexai/cubepod/pkg/egress"
)

func sampleTemplate() v1alpha1.PodTemplateSpec {
	return v1alpha1.PodTemplateSpec{
		RuntimeClassName: "kata-qemu",
		Image:            "cubeplex/sandbox-ubuntu24:latest",
		PoddImage:        "cubepod-podd:v0.1.0",
		Resources: v1alpha1.ResourceRequirements{
			CPURequest:    "2",
			CPULimit:      "4",
			MemoryRequest: "4Gi",
			MemoryLimit:   "8Gi",
		},
		Storage: v1alpha1.StorageSpec{
			StorageClassName: "mayastor-nvmeof",
			RootfsSize:       "15Gi",
			WorkspaceSize:    "30Gi",
		},
		Egress: v1alpha1.EgressConfig{
			Enabled:     false,
			Image:       "cubepod-egress:v0.1.0",
			ExchangeURL: "https://egress.cubepod.internal:8443",
		},
	}
}

// 1. Tests for BuildBlockPVCs
func TestBuildBlockPVCs_NormalAndDefaults(t *testing.T) {
	// With empty template defaults
	boxName := "test-box-1"
	emptyTpl := v1alpha1.PodTemplateSpec{}
	spec := v1alpha1.PodBoxSpec{
		RootfsGeneration: 1,
	}

	rootfsPVC, wsPVC := controller.BuildBlockPVCs(boxName, emptyTpl, spec)

	if rootfsPVC.Name != "test-box-1-rootfs-pvc" {
		t.Fatalf("expected rootfs PVC name test-box-1-rootfs-pvc, got %s", rootfsPVC.Name)
	}
	if rootfsPVC.VolumeMode != "Block" {
		t.Fatalf("expected rootfs volumeMode Block, got %s", rootfsPVC.VolumeMode)
	}
	if rootfsPVC.StorageClassName != "standard" {
		t.Fatalf("expected default storageClass standard, got %s", rootfsPVC.StorageClassName)
	}
	if rootfsPVC.Size != "10Gi" {
		t.Fatalf("expected default rootfs size 10Gi, got %s", rootfsPVC.Size)
	}
	if rootfsPVC.DataSourcePVC != "" {
		t.Fatalf("expected empty DataSourcePVC, got %s", rootfsPVC.DataSourcePVC)
	}

	if wsPVC.Name != "test-box-1-workspace-pvc" {
		t.Fatalf("expected workspace PVC name test-box-1-workspace-pvc, got %s", wsPVC.Name)
	}
	if wsPVC.VolumeMode != "Block" {
		t.Fatalf("expected workspace volumeMode Block, got %s", wsPVC.VolumeMode)
	}
	if wsPVC.Size != "20Gi" {
		t.Fatalf("expected default workspace size 20Gi, got %s", wsPVC.Size)
	}
	if wsPVC.DataSourcePVC != "" {
		t.Fatalf("expected empty DataSourcePVC for workspace, got %s", wsPVC.DataSourcePVC)
	}
}

func TestBuildBlockPVCs_CustomStorageAndGeneration(t *testing.T) {
	boxName := "custom-box"
	tpl := sampleTemplate()
	spec := v1alpha1.PodBoxSpec{
		RootfsGeneration: 3,
	}

	rootfsPVC, wsPVC := controller.BuildBlockPVCs(boxName, tpl, spec)

	if rootfsPVC.Name != "custom-box-rootfs-gen3-pvc" {
		t.Fatalf("expected rootfs PVC name custom-box-rootfs-gen3-pvc, got %s", rootfsPVC.Name)
	}
	if rootfsPVC.StorageClassName != "mayastor-nvmeof" {
		t.Fatalf("expected storageClass mayastor-nvmeof, got %s", rootfsPVC.StorageClassName)
	}
	if rootfsPVC.Size != "15Gi" {
		t.Fatalf("expected rootfs size 15Gi, got %s", rootfsPVC.Size)
	}

	// Workspace PVC must NOT have gen in name
	if wsPVC.Name != "custom-box-workspace-pvc" {
		t.Fatalf("expected workspace PVC name custom-box-workspace-pvc, got %s", wsPVC.Name)
	}
	if wsPVC.Size != "30Gi" {
		t.Fatalf("expected workspace size 30Gi, got %s", wsPVC.Size)
	}
}

func TestBuildBlockPVCs_ForkFrom(t *testing.T) {
	parentName := "parent-sandbox-42"
	childName := "child-sandbox-99"
	tpl := sampleTemplate()
	spec := v1alpha1.PodBoxSpec{
		RootfsGeneration: 1,
		ForkFrom:         &v1alpha1.ForkSource{PodBoxName: parentName},
	}

	rootfsPVC, wsPVC := controller.BuildBlockPVCs(childName, tpl, spec)

	if rootfsPVC.DataSourcePVC != "parent-sandbox-42-rootfs-pvc" {
		t.Fatalf("expected rootfs DataSourcePVC parent-sandbox-42-rootfs-pvc, got %s", rootfsPVC.DataSourcePVC)
	}
	if wsPVC.DataSourcePVC != "parent-sandbox-42-workspace-pvc" {
		t.Fatalf("expected workspace DataSourcePVC parent-sandbox-42-workspace-pvc, got %s", wsPVC.DataSourcePVC)
	}
}

// 2. Tests for BuildKataPod
func TestBuildKataPod_RuntimeInjectionAndDevices(t *testing.T) {
	boxName := "kata-box"
	tpl := sampleTemplate()
	spec := v1alpha1.PodBoxSpec{
		RootfsGeneration: 1,
	}
	status := v1alpha1.PodBoxStatus{
		PodName:          "kata-box",
		RootfsPVCName:    "kata-box-rootfs-pvc",
		WorkspacePVCName: "kata-box-workspace-pvc",
	}

	pod := controller.BuildKataPod(boxName, tpl, spec, status)

	// RuntimeClass check
	if pod.RuntimeClassName != "kata-qemu" {
		t.Fatalf("expected RuntimeClassName kata-qemu, got %s", pod.RuntimeClassName)
	}
	if pod.Name != "kata-box" {
		t.Fatalf("expected Pod name kata-box, got %s", pod.Name)
	}

	// Volumes check: must have emptyDir for /opt/cubepod/bin and PVCs for rootfs and workspace
	var foundBinVol, foundRootfsVol, foundWsVol bool
	for _, vol := range pod.Volumes {
		if vol.Name == "cubepod-bin" && vol.EmptyDir {
			foundBinVol = true
		}
		if vol.Name == "rootfs-volume" && vol.PersistentVolumeClaim == "kata-box-rootfs-pvc" {
			foundRootfsVol = true
		}
		if vol.Name == "workspace-volume" && vol.PersistentVolumeClaim == "kata-box-workspace-pvc" {
			foundWsVol = true
		}
	}
	if !foundBinVol {
		t.Fatal("expected emptyDir volume cubepod-bin")
	}
	if !foundRootfsVol {
		t.Fatal("expected PVC volume rootfs-volume")
	}
	if !foundWsVol {
		t.Fatal("expected PVC volume workspace-volume")
	}

	// InitContainer check: podd-installer
	if len(pod.InitContainers) != 1 {
		t.Fatalf("expected exactly 1 initContainer, got %d", len(pod.InitContainers))
	}
	initC := pod.InitContainers[0]
	if initC.Name != "podd-installer" {
		t.Fatalf("expected initContainer name podd-installer, got %s", initC.Name)
	}
	if initC.Image != "cubepod-podd:v0.1.0" {
		t.Fatalf("expected initContainer image cubepod-podd:v0.1.0, got %s", initC.Image)
	}
	var initMountedBin bool
	for _, m := range initC.VolumeMounts {
		if m.Name == "cubepod-bin" && m.MountPath == "/opt/cubepod/bin" {
			initMountedBin = true
		}
	}
	if !initMountedBin {
		t.Fatal("expected podd-installer to mount cubepod-bin to /opt/cubepod/bin")
	}

	// Main container check
	if len(pod.Containers) != 1 {
		t.Fatalf("expected exactly 1 container without egress, got %d", len(pod.Containers))
	}
	mainC := pod.Containers[0]
	if mainC.Name != "sandbox" {
		t.Fatalf("expected container name sandbox, got %s", mainC.Name)
	}
	if mainC.Image != "cubeplex/sandbox-ubuntu24:latest" {
		t.Fatalf("expected container image cubeplex/sandbox-ubuntu24:latest, got %s", mainC.Image)
	}
	expectedCmd := []string{"/opt/cubepod/bin/podd-init", "/opt/cubepod/bin/podd"}
	if !slices.Equal(mainC.Command, expectedCmd) {
		t.Fatalf("expected command %v, got %v", expectedCmd, mainC.Command)
	}

	var mainMountedBin bool
	for _, m := range mainC.VolumeMounts {
		if m.Name == "cubepod-bin" && m.MountPath == "/opt/cubepod/bin" {
			mainMountedBin = true
		}
	}
	if !mainMountedBin {
		t.Fatal("expected main container to mount /opt/cubepod/bin")
	}

	// Check volumeDevices: /dev/cubepod-rootfs & /dev/cubepod-workspace
	var foundRootfsDev, foundWsDev bool
	for _, d := range mainC.VolumeDevices {
		if d.Name == "rootfs-volume" && d.DevicePath == "/dev/cubepod-rootfs" {
			foundRootfsDev = true
		}
		if d.Name == "workspace-volume" && d.DevicePath == "/dev/cubepod-workspace" {
			foundWsDev = true
		}
	}
	if !foundRootfsDev {
		t.Fatal("expected main container volumeDevice /dev/cubepod-rootfs")
	}
	if !foundWsDev {
		t.Fatal("expected main container volumeDevice /dev/cubepod-workspace")
	}
}

func TestBuildKataPod_EgressSidecar(t *testing.T) {
	boxName := "egress-box"
	tpl := sampleTemplate()
	tpl.Egress.Enabled = true

	spec := v1alpha1.PodBoxSpec{
		RootfsGeneration: 1,
		NetworkPolicy: &v1alpha1.NetworkPolicySpec{
			DefaultAction: v1alpha1.NetworkDefaultDeny,
			SecretBindings: []v1alpha1.SecretBinding{
				{
					EnvName:     "GITHUB_TOKEN",
					Placeholder: "cpodref_ABC1234567890",
				},
			},
		},
	}
	status := v1alpha1.PodBoxStatus{
		PodName:          "egress-box",
		RootfsPVCName:    "egress-box-rootfs-pvc",
		WorkspacePVCName: "egress-box-workspace-pvc",
	}

	pod := controller.BuildKataPod(boxName, tpl, spec, status)

	// Volumes must contain egress-mtls secret volume
	var foundEgressMtlsVol bool
	for _, vol := range pod.Volumes {
		if vol.Name == "egress-mtls" && vol.SecretName == "egress-box-egress-mtls" {
			foundEgressMtlsVol = true
		}
	}
	if !foundEgressMtlsVol {
		t.Fatal("expected secret volume egress-mtls")
	}

	// Must have 2 containers: sandbox + egress
	if len(pod.Containers) != 2 {
		t.Fatalf("expected 2 containers (main + egress sidecar), got %d", len(pod.Containers))
	}

	egressC := pod.Containers[1]
	if egressC.Name != "egress" {
		t.Fatalf("expected sidecar name egress, got %s", egressC.Name)
	}
	if egressC.Image != "cubepod-egress:v0.1.0" {
		t.Fatalf("expected sidecar image cubepod-egress:v0.1.0, got %s", egressC.Image)
	}

	var mountedCerts bool
	for _, m := range egressC.VolumeMounts {
		if m.Name == "egress-mtls" && m.MountPath == "/etc/cubepod/certs" && m.ReadOnly {
			mountedCerts = true
		}
	}
	if !mountedCerts {
		t.Fatal("expected egress sidecar to mount /etc/cubepod/certs as read-only")
	}

	var hasExchangeURL, hasSandboxID bool
	for _, env := range egressC.Env {
		if env.Name == "EXCHANGE_URL" && env.Value == "https://egress.cubepod.internal:8443" {
			hasExchangeURL = true
		}
		if env.Name == "SANDBOX_ID" && env.Value == boxName {
			hasSandboxID = true
		}
	}
	if !hasExchangeURL || !hasSandboxID {
		t.Fatalf("missing required egress env vars: %v", egressC.Env)
	}

	// Main container must have secret binding env var placeholder
	mainC := pod.Containers[0]
	var foundSecretBinding bool
	for _, env := range mainC.Env {
		if env.Name == "GITHUB_TOKEN" && env.Value == "cpodref_ABC1234567890" {
			foundSecretBinding = true
		}
	}
	if !foundSecretBinding {
		t.Fatal("expected GITHUB_TOKEN secret binding in main container env")
	}
}

// 3. Tests for Pre-attached PodWarmPool manager
func TestPodWarmPool_ReconcileAndClaim(t *testing.T) {
	ctx := context.Background()
	r := controller.NewReconciler()

	tpl := sampleTemplate()
	r.RegisterTemplate("base-tpl", tpl)

	storedTpl, ok := r.GetTemplate("base-tpl")
	if !ok || storedTpl.RuntimeClassName != "kata-qemu" {
		t.Fatalf("expected registered template base-tpl")
	}

	// Reconcile warm pool with 3 replicas
	poolSpec := v1alpha1.PodWarmPoolSpec{
		TemplateRef: "base-tpl",
		Replicas:    3,
	}
	wpStatus, err := r.ReconcileWarmPool(ctx, "pool-a", poolSpec)
	if err != nil {
		t.Fatalf("ReconcileWarmPool failed: %v", err)
	}
	if wpStatus.ReadyReplicas != 3 || wpStatus.AvailableReplicas != 3 {
		t.Fatalf("expected 3 ready/available replicas, got ready=%d avail=%d",
			wpStatus.ReadyReplicas, wpStatus.AvailableReplicas)
	}

	// Claim 1 warm pod via fresh PodBox creation with WarmPoolRef
	boxSpec := v1alpha1.PodBoxSpec{
		TemplateRef:      "base-tpl",
		WarmPoolRef:      "pool-a",
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
	}
	boxStatus, err := r.Reconcile(ctx, "agent-box-1", boxSpec)
	if err != nil {
		t.Fatalf("Reconcile with WarmPoolRef failed: %v", err)
	}

	if boxStatus.Phase != v1alpha1.PodBoxPhaseRunning {
		t.Fatalf("expected phase Running, got %s", boxStatus.Phase)
	}
	if boxStatus.Reason != "WarmPoolClaimed" {
		t.Fatalf("expected reason WarmPoolClaimed, got %s", boxStatus.Reason)
	}
	if boxStatus.PodName == "" || boxStatus.RootfsPVCName == "" || boxStatus.WorkspacePVCName == "" {
		t.Fatalf("warm pod values not assigned: %+v", boxStatus)
	}

	// Warm pool should now have 2 available replicas
	wpStatus2, ok := r.GetWarmPoolStatus("pool-a")
	if !ok {
		t.Fatal("failed to get warm pool status")
	}
	if wpStatus2.AvailableReplicas != 2 || wpStatus2.ReadyReplicas != 2 {
		t.Fatalf("expected 2 available replicas after claim, got %d", wpStatus2.AvailableReplicas)
	}

	// Claim second warm pod directly via ClaimWarmPod
	entry, err := r.ClaimWarmPod(ctx, "pool-a", "agent-box-2")
	if err != nil {
		t.Fatalf("ClaimWarmPod failed: %v", err)
	}
	if entry.ClaimedBy != "agent-box-2" || !entry.Claimed {
		t.Fatalf("entry not properly marked claimed: %+v", entry)
	}
	if entry.PodManifest.Labels["cubepod.io/warmpool"] != "pool-a" ||
		entry.PodManifest.Labels["cubepod.io/template"] != "base-tpl" ||
		entry.PodManifest.Labels["cubepod.io/claimed"] != "true" {
		t.Fatalf("unexpected entry podManifest labels: %+v", entry.PodManifest.Labels)
	}

	// Warm pool should now have 1 available replica
	wpStatus3, _ := r.GetWarmPoolStatus("pool-a")
	if wpStatus3.AvailableReplicas != 1 {
		t.Fatalf("expected 1 available replica, got %d", wpStatus3.AvailableReplicas)
	}

	// Claim third
	_, err = r.ClaimWarmPod(ctx, "pool-a", "agent-box-3")
	if err != nil {
		t.Fatalf("third claim failed: %v", err)
	}

	// Claiming fourth should fail because pool is exhausted
	_, err = r.ClaimWarmPod(ctx, "pool-a", "agent-box-4")
	if err == nil {
		t.Fatal("expected error claiming from exhausted warm pool, got nil")
	}

	// Reconcile a PodBox targeting exhausted pool should fail
	_, err = r.Reconcile(ctx, "agent-box-5", boxSpec)
	if err == nil {
		t.Fatal("expected error reconciling box with exhausted warm pool, got nil")
	}

	// Scale up warm pool to 2 new replicas
	poolSpec.Replicas = 2
	wpStatusScaled, err := r.ReconcileWarmPool(ctx, "pool-a", poolSpec)
	if err != nil {
		t.Fatalf("scaling warm pool failed: %v", err)
	}
	if wpStatusScaled.AvailableReplicas != 2 {
		t.Fatalf("expected 2 available replicas after scaling, got %d", wpStatusScaled.AvailableReplicas)
	}
}

// 4. Tests for CoW Fork support
func TestReconcile_CoWFork(t *testing.T) {
	ctx := context.Background()
	r := controller.NewReconciler()
	r.RegisterTemplate("standard-node", sampleTemplate())

	// 1. Reconcile parent sandbox
	parentSpec := v1alpha1.PodBoxSpec{
		TemplateRef:      "standard-node",
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
	}
	parentStatus, err := r.Reconcile(ctx, "parent-box", parentSpec)
	if err != nil {
		t.Fatalf("create parent failed: %v", err)
	}
	if parentStatus.RootfsPVCName != "parent-box-rootfs-pvc" {
		t.Fatalf("unexpected parent rootfs PVC: %s", parentStatus.RootfsPVCName)
	}

	// 2. Reconcile child sandbox with ForkFrom
	childSpec := v1alpha1.PodBoxSpec{
		TemplateRef:      "standard-node",
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
		ForkFrom:         &v1alpha1.ForkSource{PodBoxName: "parent-box"},
	}
	childStatus, err := r.Reconcile(ctx, "child-box", childSpec)
	if err != nil {
		t.Fatalf("create child fork failed: %v", err)
	}

	if childStatus.Phase != v1alpha1.PodBoxPhaseRunning {
		t.Fatalf("expected child Running, got %s", childStatus.Phase)
	}
	if childStatus.Reason != "ForkCloned" {
		t.Fatalf("expected child reason ForkCloned, got %s", childStatus.Reason)
	}

	// 3. Verify BuildBlockPVCs generates DataSourcePVC for child pointing to parent's PVCs
	tpl := sampleTemplate()
	rootfsPVC, wsPVC := controller.BuildBlockPVCs("child-box", tpl, childSpec)
	if rootfsPVC.DataSourcePVC != "parent-box-rootfs-pvc" {
		t.Fatalf("expected child rootfs DataSourcePVC parent-box-rootfs-pvc, got %s", rootfsPVC.DataSourcePVC)
	}
	if wsPVC.DataSourcePVC != "parent-box-workspace-pvc" {
		t.Fatalf("expected child workspace DataSourcePVC parent-box-workspace-pvc, got %s", wsPVC.DataSourcePVC)
	}
}

// 5. Tests for RootFS Reset preserving Workspace PVC
func TestReconcile_RootFSResetPreservesWorkspace(t *testing.T) {
	ctx := context.Background()
	r := controller.NewReconciler()
	r.RegisterTemplate("ubuntu-node", sampleTemplate())

	spec := v1alpha1.PodBoxSpec{
		TemplateRef:      "ubuntu-node",
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
	}
	status1, err := r.Reconcile(ctx, "reset-box", spec)
	if err != nil {
		t.Fatalf("initial reconcile failed: %v", err)
	}

	origWorkspacePVC := status1.WorkspacePVCName
	if status1.RootfsPVCName != "reset-box-rootfs-pvc" {
		t.Fatalf("unexpected gen1 rootfs PVC: %s", status1.RootfsPVCName)
	}

	// Reset RootFS to generation 2
	spec.RootfsGeneration = 2
	status2, err := r.Reconcile(ctx, "reset-box", spec)
	if err != nil {
		t.Fatalf("gen2 reconcile failed: %v", err)
	}

	if status2.RootfsPVCName != "reset-box-rootfs-gen2-pvc" {
		t.Fatalf("expected gen2 rootfs PVC reset-box-rootfs-gen2-pvc, got %s", status2.RootfsPVCName)
	}
	if status2.WorkspacePVCName != origWorkspacePVC {
		t.Fatalf("Workspace PVC MUST be preserved across resets! Expected %s, got %s",
			origWorkspacePVC, status2.WorkspacePVCName)
	}
	if status2.Reason != "RootFSReset" {
		t.Fatalf("expected reason RootFSReset, got %s", status2.Reason)
	}
}

// 6. Tests for ReapIdle respecting IdleTimeoutSeconds and LeaseExpiresAt
func TestReapIdle_IdleTimeoutAndLeaseProtection(t *testing.T) {
	ctx := context.Background()
	r := controller.NewReconciler()

	now := time.Now().UTC()
	past := now.Add(-120 * time.Second)
	activeLease := now.Add(300 * time.Second)
	expiredLease := now.Add(-30 * time.Second)

	// Box 1: Idle timeout 60s, last activity 120s ago, no lease -> SHOULD PAUSE
	spec1 := v1alpha1.PodBoxSpec{
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
		Lifecycle: v1alpha1.LifecyclePolicy{
			IdleTimeoutSeconds: 60,
		},
	}
	_, _ = r.Reconcile(ctx, "idle-unleased-box", spec1)
	_ = r.TouchActivity("idle-unleased-box", past)

	// Box 2: Idle timeout 60s, last activity 120s ago, ACTIVE LEASE -> MUST NOT PAUSE
	spec2 := v1alpha1.PodBoxSpec{
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
		Lifecycle: v1alpha1.LifecyclePolicy{
			IdleTimeoutSeconds: 60,
			LeaseExpiresAt:     &activeLease,
		},
	}
	_, _ = r.Reconcile(ctx, "idle-leased-box", spec2)
	_ = r.TouchActivity("idle-leased-box", past)

	// Box 3: Idle timeout 60s, last activity 120s ago, EXPIRED LEASE -> SHOULD PAUSE
	spec3 := v1alpha1.PodBoxSpec{
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
		Lifecycle: v1alpha1.LifecyclePolicy{
			IdleTimeoutSeconds: 60,
			LeaseExpiresAt:     &expiredLease,
		},
	}
	_, _ = r.Reconcile(ctx, "idle-expired-lease-box", spec3)
	_ = r.TouchActivity("idle-expired-lease-box", past)

	// Box 4: Active box, last activity 10s ago, idle timeout 60s -> MUST NOT PAUSE
	recent := now.Add(-10 * time.Second)
	spec4 := v1alpha1.PodBoxSpec{
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
		Lifecycle: v1alpha1.LifecyclePolicy{
			IdleTimeoutSeconds: 60,
		},
	}
	_, _ = r.Reconcile(ctx, "active-box", spec4)
	_ = r.TouchActivity("active-box", recent)

	// Run ReapIdle at 'now'
	paused, terminated := r.ReapIdle(ctx, now)

	if len(terminated) != 0 {
		t.Fatalf("expected 0 terminated sandboxes, got %v", terminated)
	}

	expectedPaused := []string{"idle-expired-lease-box", "idle-unleased-box"}
	slices.Sort(expectedPaused)
	if !slices.Equal(paused, expectedPaused) {
		t.Fatalf("expected paused %v, got %v", expectedPaused, paused)
	}

	// Verify status of paused boxes
	box1Status, _ := r.GetBox("idle-unleased-box")
	if box1Status.Phase != v1alpha1.PodBoxPhasePaused || box1Status.Reason != "IdlePaused" {
		t.Fatalf("unexpected box1 status: %+v", box1Status)
	}

	// Verify status of leased box remains Running
	box2Status, _ := r.GetBox("idle-leased-box")
	if box2Status.Phase != v1alpha1.PodBoxPhaseRunning {
		t.Fatalf("leased box was unexpectedly paused! Status: %+v", box2Status)
	}
}

// 7. Tests for ReapIdle PausedTTL expiration
func TestReapIdle_PausedTTL(t *testing.T) {
	ctx := context.Background()
	r := controller.NewReconciler()

	now := time.Now().UTC()

	// Box 1: Paused, TTL 100s, paused 200s ago -> SHOULD TERMINATE
	spec1 := v1alpha1.PodBoxSpec{
		DesiredState:     v1alpha1.DesiredStatePaused,
		RootfsGeneration: 1,
		Lifecycle: v1alpha1.LifecyclePolicy{
			PausedTTLSeconds: 100,
		},
	}
	_, _ = r.Reconcile(ctx, "expired-paused-box", spec1)
	oldPause := now.Add(-200 * time.Second)
	_ = r.SetPausedAt("expired-paused-box", oldPause)

	// Box 2: Paused, TTL 100s, paused 30s ago -> MUST NOT TERMINATE
	spec2 := v1alpha1.PodBoxSpec{
		DesiredState:     v1alpha1.DesiredStatePaused,
		RootfsGeneration: 1,
		Lifecycle: v1alpha1.LifecyclePolicy{
			PausedTTLSeconds: 100,
		},
	}
	_, _ = r.Reconcile(ctx, "recent-paused-box", spec2)

	paused, terminated := r.ReapIdle(ctx, now)
	if len(paused) != 0 {
		t.Fatalf("expected 0 paused, got %v", paused)
	}
	if !slices.Equal(terminated, []string{"expired-paused-box"}) {
		t.Fatalf("expected terminated [expired-paused-box], got %v", terminated)
	}

	stTerm, _ := r.GetBox("expired-paused-box")
	if stTerm.Phase != v1alpha1.PodBoxPhaseTerminated || stTerm.Reason != "PausedTTLExpired" {
		t.Fatalf("unexpected terminated box status: %+v", stTerm)
	}
}

// 8. Test Concurrency and Race Safety
func TestConcurrentWarmPoolAndClaims(t *testing.T) {
	ctx := context.Background()
	r := controller.NewReconciler()

	r.RegisterTemplate("conc-tpl", sampleTemplate())
	_, err := r.ReconcileWarmPool(ctx, "conc-pool", v1alpha1.PodWarmPoolSpec{
		TemplateRef: "conc-tpl",
		Replicas:    20,
	})
	if err != nil {
		t.Fatalf("warm pool setup failed: %v", err)
	}

	var wg sync.WaitGroup
	claimedBoxes := make([]string, 15)
	for i := 0; i < 15; i++ {
		wg.Add(1)
		boxName := fmt.Sprintf("conc-box-%d", i)
		claimedBoxes[i] = boxName
		go func(name string) {
			defer wg.Done()
			spec := v1alpha1.PodBoxSpec{
				TemplateRef:      "conc-tpl",
				WarmPoolRef:      "conc-pool",
				DesiredState:     v1alpha1.DesiredStateRunning,
				RootfsGeneration: 1,
			}
			_, claimErr := r.Reconcile(ctx, name, spec)
			if claimErr != nil {
				t.Errorf("concurrent reconcile error for %s: %v", name, claimErr)
			}
		}(boxName)
	}
	wg.Wait()

	st, ok := r.GetWarmPoolStatus("conc-pool")
	if !ok {
		t.Fatal("failed to get status")
	}
	if st.AvailableReplicas != 5 {
		t.Fatalf("expected 5 remaining available replicas, got %d", st.AvailableReplicas)
	}
}

func TestReconciler_SyncFromKube_WarmPoolDeletionCleanup(t *testing.T) {
	ctx := context.Background()
	memKube := controller.NewMemoryKubeClient()
	r := controller.NewReconciler(
		controller.WithKubeClient(memKube),
		controller.WithNamespace("cubepod-workloads"),
	)

	// 1. Create warmpool with 2 replicas
	poolSpec := v1alpha1.PodWarmPoolSpec{
		TemplateRef: "base-tpl",
		Replicas:    2,
	}
	_, err := r.ReconcileWarmPool(ctx, "delete-pool", poolSpec)
	if err != nil {
		t.Fatalf("ReconcileWarmPool failed: %v", err)
	}

	// 2. Claim 1 replica
	claimed, err := r.ClaimWarmPod(ctx, "delete-pool", "claimer-box")
	if err != nil {
		t.Fatalf("ClaimWarmPod failed: %v", err)
	}

	// Identify unclaimed entry
	specs := r.GetWarmPoolSpecs()
	if _, ok := specs["delete-pool"]; !ok {
		t.Fatal("expected delete-pool in specs")
	}

	var unclaimedPodName, unclaimedRootfsPVC, unclaimedWorkspacePVC string
	pods, err := memKube.ListPods(ctx, "cubepod-workloads", "")
	if err != nil {
		t.Fatalf("ListPods failed: %v", err)
	}
	for _, pod := range pods {
		if strings.HasPrefix(pod.Name, "delete-pool-warm-") && pod.Name != claimed.PodName {
			unclaimedPodName = pod.Name
			break
		}
	}
	if unclaimedPodName == "" {
		t.Fatal("expected to find unclaimed pod in kubeClient")
	}
	// PodName is <entryID>, PVCs are <entryID>-rootfs-pvc and <entryID>-workspace-pvc
	entryID := unclaimedPodName
	unclaimedRootfsPVC = entryID + "-rootfs-pvc"
	unclaimedWorkspacePVC = entryID + "-workspace-pvc"

	// 3. Delete the PodWarmPool CR from Kubernetes (e.g. via kubectl delete podwarmpool)
	if err := memKube.DeletePodWarmPool(ctx, "cubepod-workloads", "delete-pool"); err != nil {
		t.Fatalf("DeletePodWarmPool failed: %v", err)
	}

	// 4. Set pool createdAt to > 10s ago to pass the stale deletion window guard
	r.SetPoolCreatedAt("delete-pool", time.Now().Add(-15*time.Second))

	// SyncFromKube should detect that delete-pool is gone, delete unclaimed Pod & PVCs, and remove from r.warmPools
	_, err = r.SyncFromKube(ctx)
	if err != nil {
		t.Fatalf("SyncFromKube failed: %v", err)
	}

	// Verify delete-pool is deleted from r.warmPools
	if _, exists := r.GetWarmPoolSpecs()["delete-pool"]; exists {
		t.Fatal("expected delete-pool to be removed from reconciler warmPools")
	}

	// Verify unclaimed pod and PVCs were deleted from Kubernetes
	if _, exists := memKube.GetPod("cubepod-workloads", unclaimedPodName); exists {
		t.Fatalf("expected unclaimed pod %s to be deleted from K8s", unclaimedPodName)
	}
	if _, exists := memKube.GetPVC("cubepod-workloads", unclaimedRootfsPVC); exists {
		t.Fatalf("expected unclaimed rootfs PVC %s to be deleted from K8s", unclaimedRootfsPVC)
	}
	if _, exists := memKube.GetPVC("cubepod-workloads", unclaimedWorkspacePVC); exists {
		t.Fatalf("expected unclaimed workspace PVC %s to be deleted from K8s", unclaimedWorkspacePVC)
	}

	// Verify claimed pod and PVCs were NOT deleted
	if _, exists := memKube.GetPod("cubepod-workloads", claimed.PodName); !exists {
		t.Fatalf("expected claimed pod %s to be preserved in K8s", claimed.PodName)
	}
	if _, exists := memKube.GetPVC("cubepod-workloads", claimed.RootfsPVCName); !exists {
		t.Fatalf("expected claimed rootfs PVC %s to be preserved in K8s", claimed.RootfsPVCName)
	}
	if _, exists := memKube.GetPVC("cubepod-workloads", claimed.WorkspacePVCName); !exists {
		t.Fatalf("expected claimed workspace PVC %s to be preserved in K8s", claimed.WorkspacePVCName)
	}
}

func TestReconciler_ReconcileWarmPool_Status404_DoesNotRecreate(t *testing.T) {
	ctx := context.Background()
	memKube := controller.NewMemoryKubeClient()
	r := controller.NewReconciler(
		controller.WithKubeClient(memKube),
		controller.WithNamespace("cubepod-workloads"),
	)

	poolSpec := v1alpha1.PodWarmPoolSpec{
		TemplateRef: "base-tpl",
		Replicas:    1,
	}

	// 1. Initial creation via ReconcileWarmPool: creates the CR in KubeClient and marks persisted = true
	st, err := r.ReconcileWarmPool(ctx, "deleted-pool", poolSpec)
	if err != nil {
		t.Fatalf("ReconcileWarmPool failed: %v", err)
	}
	if st.AvailableReplicas != 1 {
		t.Fatalf("expected 1 available replica, got %d", st.AvailableReplicas)
	}
	if _, err := memKube.GetPodWarmPool(ctx, "cubepod-workloads", "deleted-pool"); err != nil {
		t.Fatalf("expected initial ReconcileWarmPool to persist CR to KubeClient: %v", err)
	}

	// 2. Simulate deletion from Kubernetes (e.g. kubectl delete podwarmpool)
	if err := memKube.DeletePodWarmPool(ctx, "cubepod-workloads", "deleted-pool"); err != nil {
		t.Fatalf("DeletePodWarmPool failed: %v", err)
	}

	// 3. Subsequent tick: pool.persisted is true, UpdatePodWarmPoolStatus returns 404, skips recreation!
	st2, err := r.ReconcileWarmPool(ctx, "deleted-pool", poolSpec)
	if err != nil {
		t.Fatalf("subsequent ReconcileWarmPool failed: %v", err)
	}
	if st2.AvailableReplicas != 1 {
		t.Fatalf("expected 1 available replica, got %d", st2.AvailableReplicas)
	}

	// Ensure memKube did NOT have UpsertPodWarmPool called (it was not recreated)
	if _, err := memKube.GetPodWarmPool(ctx, "cubepod-workloads", "deleted-pool"); err == nil {
		t.Fatal("expected deleted-pool NOT to be recreated in KubeClient on status 404")
	}
}

func TestReconciler_ClaimWarmPod_PatchesLabels(t *testing.T) {
	ctx := context.Background()
	memKube := controller.NewMemoryKubeClient()
	r := controller.NewReconciler(
		controller.WithKubeClient(memKube),
		controller.WithNamespace("cubepod-workloads"),
	)

	_, err := r.ReconcileWarmPool(ctx, "label-pool", v1alpha1.PodWarmPoolSpec{
		TemplateRef: "base-tpl",
		Replicas:    1,
	})
	if err != nil {
		t.Fatalf("ReconcileWarmPool failed: %v", err)
	}

	// Before claim, check standby pod labels
	pods, err := memKube.ListPods(ctx, "cubepod-workloads", "")
	if err != nil {
		t.Fatalf("ListPods failed: %v", err)
	}
	if len(pods) != 1 {
		t.Fatalf("expected 1 pod in kubeClient, got %d", len(pods))
	}
	if pods[0].Labels["cubepod.io/claimed"] != "false" {
		t.Fatalf("expected claimed=false before claim, got %s", pods[0].Labels["cubepod.io/claimed"])
	}

	// Claim the pod
	entry, err := r.ClaimWarmPod(ctx, "label-pool", "claimer-box-123")
	if err != nil {
		t.Fatalf("ClaimWarmPod failed: %v", err)
	}

	// Entry labels updated
	if entry.PodManifest.Labels["cubepod.io/claimed"] != "true" {
		t.Fatalf("expected entry label claimed=true, got %s", entry.PodManifest.Labels["cubepod.io/claimed"])
	}
	if entry.PodManifest.Labels["cubepod.io/claimed-by"] != "claimer-box-123" {
		t.Fatalf("expected entry label claimed-by=claimer-box-123, got %s", entry.PodManifest.Labels["cubepod.io/claimed-by"])
	}

	// KubeClient pod labels patched
	patchedPod, ok := memKube.GetPod("cubepod-workloads", entry.PodName)
	if !ok {
		t.Fatalf("expected pod %s in kubeClient", entry.PodName)
	}
	if patchedPod.Labels["cubepod.io/claimed"] != "true" {
		t.Fatalf("expected patched pod label claimed=true, got %s", patchedPod.Labels["cubepod.io/claimed"])
	}
	if patchedPod.Labels["cubepod.io/claimed-by"] != "claimer-box-123" {
		t.Fatalf("expected patched pod label claimed-by=claimer-box-123, got %s", patchedPod.Labels["cubepod.io/claimed-by"])
	}
}

func TestBuildKataPod_ClaimLabels(t *testing.T) {
	tpl := v1alpha1.PodTemplateSpec{
		RuntimeClassName: "none",
	}

	// 1. Standby pod in pool: boxName starts with pool-warm-
	standbySpec := v1alpha1.PodBoxSpec{
		WarmPoolRef: "my-pool",
		TemplateRef: "my-tpl",
	}
	standbyStatus := v1alpha1.PodBoxStatus{}
	standbyPod := controller.BuildKataPod("my-pool-warm-1", tpl, standbySpec, standbyStatus, "Filesystem")
	if standbyPod.Labels["cubepod.io/claimed"] != "false" {
		t.Fatalf("expected standby pod claimed=false, got %s", standbyPod.Labels["cubepod.io/claimed"])
	}
	if _, ok := standbyPod.Labels["cubepod.io/claimed-by"]; ok {
		t.Fatalf("standby pod should not have claimed-by label, got %s", standbyPod.Labels["cubepod.io/claimed-by"])
	}

	// 2. Claimed pod: boxName is the sandbox name
	claimSpec := v1alpha1.PodBoxSpec{
		WarmPoolRef: "my-pool",
		TemplateRef: "my-tpl",
	}
	claimStatus := v1alpha1.PodBoxStatus{
		Reason:  "WarmPoolClaimed",
		PodName: "my-pool-warm-1",
	}
	claimedPod := controller.BuildKataPod("sandbox-claimer", tpl, claimSpec, claimStatus, "Filesystem")
	if claimedPod.Labels["cubepod.io/claimed"] != "true" {
		t.Fatalf("expected claimed pod claimed=true, got %s", claimedPod.Labels["cubepod.io/claimed"])
	}
	if claimedPod.Labels["cubepod.io/claimed-by"] != "sandbox-claimer" {
		t.Fatalf("expected claimed pod claimed-by=sandbox-claimer, got %s", claimedPod.Labels["cubepod.io/claimed-by"])
	}
}

type failingPatchKubeClient struct {
	*controller.MemoryKubeClient
	failPodNames   map[string]bool
	transientError bool
}

func (f *failingPatchKubeClient) PatchPodLabels(ctx context.Context, ns, name string, labels map[string]string) error {
	if f.failPodNames[name] {
		if f.transientError {
			return fmt.Errorf("injected transient PatchPodLabels failure for %s", name)
		}
		return fmt.Errorf("%w: injected CAS failure for %s", controller.ErrCASConflict, name)
	}
	return f.MemoryKubeClient.PatchPodLabels(ctx, ns, name, labels)
}

func (f *failingPatchKubeClient) ClaimPod(ctx context.Context, ns, name, boxName string) error {
	if f.failPodNames[name] {
		if f.transientError {
			return fmt.Errorf("injected transient ClaimPod failure for %s", name)
		}
		return fmt.Errorf("%w: injected CAS failure for %s", controller.ErrCASConflict, name)
	}
	return f.MemoryKubeClient.ClaimPod(ctx, ns, name, boxName)
}

func TestReconciler_ClaimWarmPod_PatchFailureSkipsPod(t *testing.T) {
	ctx := context.Background()
	memKube := controller.NewMemoryKubeClient()
	failingKube := &failingPatchKubeClient{
		MemoryKubeClient: memKube,
		failPodNames:     make(map[string]bool),
	}

	r := controller.NewReconciler(
		controller.WithKubeClient(failingKube),
		controller.WithNamespace("cubepod-workloads"),
	)

	// Create pool with 2 replicas
	_, err := r.ReconcileWarmPool(ctx, "patch-fail-pool", v1alpha1.PodWarmPoolSpec{
		TemplateRef: "base-tpl",
		Replicas:    2,
	})
	if err != nil {
		t.Fatalf("ReconcileWarmPool failed: %v", err)
	}

	entries := r.GetWarmPoolEntries("patch-fail-pool")
	if len(entries) != 2 {
		t.Fatalf("expected 2 warm pool entries, got %d", len(entries))
	}

	pod1 := entries[0].PodName
	pod2 := entries[1].PodName

	// Inject failure on pod1
	failingKube.failPodNames[pod1] = true

	// Claiming should fail on pod1, skip it, and claim pod2 successfully
	claimedEntry, err := r.ClaimWarmPod(ctx, "patch-fail-pool", "claimer-box-1")
	if err != nil {
		t.Fatalf("ClaimWarmPod should have succeeded by picking pod2, got: %v", err)
	}
	if claimedEntry.PodName != pod2 {
		t.Fatalf("expected claimed entry to be %s, got %s", pod2, claimedEntry.PodName)
	}

	// pod1 CAS claim failed, so it was marked Claimed with ClaimedBy = other-replica in local memory
	status, ok := r.GetWarmPoolStatus("patch-fail-pool")
	if !ok || status.AvailableReplicas != 0 {
		t.Fatalf("expected 0 available replicas remaining, got %d", status.AvailableReplicas)
	}

	// Second claim should fail since pod1 was marked claimed by other replica and no other standby is available
	_, err = r.ClaimWarmPod(ctx, "patch-fail-pool", "claimer-box-2")
	if err == nil {
		t.Fatal("expected ClaimWarmPod to fail when all available pods fail PatchPodLabels")
	}

	// Unclaimed pod1 remains unclaimed
	p1, _ := memKube.GetPod("cubepod-workloads", pod1)
	if p1.Labels["cubepod.io/claimed"] != "false" {
		t.Fatalf("expected pod1 to remain claimed=false in kubeClient, got %s", p1.Labels["cubepod.io/claimed"])
	}
}

func TestReconciler_SyncFromKube_RebuildsEntriesAndCounter(t *testing.T) {
	ctx := context.Background()
	memKube := controller.NewMemoryKubeClient()

	// 1. Pre-populate Kubernetes APIServer with a PodWarmPool CR
	poolCR := v1alpha1.PodWarmPool{
		APIVersion: "cubepod.io/v1alpha1",
		Kind:       "PodWarmPool",
		Metadata: v1alpha1.ObjectMeta{
			Name:      "rebuild-pool",
			Namespace: "cubepod-workloads",
		},
		Spec: v1alpha1.PodWarmPoolSpec{
			TemplateRef: "ubuntu:24.04",
			Replicas:    2,
		},
	}
	if err := memKube.UpsertPodWarmPool(ctx, poolCR); err != nil {
		t.Fatalf("UpsertPodWarmPool failed: %v", err)
	}

	// 2. Pre-populate 2 pods: pod-1 is claimed, pod-2 is standby
	pod1 := controller.PodManifest{
		Name:      "rebuild-pool-warm-1",
		Namespace: "cubepod-workloads",
		Labels: map[string]string{
			"cubepod.io/warmpool":   "rebuild-pool",
			"cubepod.io/template":   "ubuntu:24.04",
			"cubepod.io/claimed":    "true",
			"cubepod.io/claimed-by": "existing-sandbox-1",
		},
	}
	pod2 := controller.PodManifest{
		Name:      "rebuild-pool-warm-2",
		Namespace: "cubepod-workloads",
		Labels: map[string]string{
			"cubepod.io/warmpool": "rebuild-pool",
			"cubepod.io/template": "ubuntu:24.04",
			"cubepod.io/claimed":  "false",
		},
	}
	if _, err := memKube.EnsurePod(ctx, pod1); err != nil {
		t.Fatalf("EnsurePod 1 failed: %v", err)
	}
	if _, err := memKube.EnsurePod(ctx, pod2); err != nil {
		t.Fatalf("EnsurePod 2 failed: %v", err)
	}

	// 3. Fresh Reconciler (simulating restart)
	r := controller.NewReconciler(
		controller.WithKubeClient(memKube),
		controller.WithNamespace("cubepod-workloads"),
	)

	// Before sync: 0 warm pools in memory
	if _, ok := r.GetWarmPoolStatus("rebuild-pool"); ok {
		t.Fatal("expected rebuild-pool not to exist in memory before sync")
	}

	// Recover state via SyncFromKube
	if _, err := r.SyncFromKube(ctx); err != nil {
		t.Fatalf("SyncFromKube failed: %v", err)
	}

	// Status should show 1 available replica (pod-2)
	st, ok := r.GetWarmPoolStatus("rebuild-pool")
	if !ok {
		t.Fatal("expected rebuild-pool in memory after sync")
	}
	if st.AvailableReplicas != 1 {
		t.Fatalf("expected 1 available replica after sync, got %d", st.AvailableReplicas)
	}

	// Claim the single available standby pod
	claimed, err := r.ClaimWarmPod(ctx, "rebuild-pool", "new-box-alpha")
	if err != nil {
		t.Fatalf("ClaimWarmPod failed: %v", err)
	}
	if claimed.PodName != "rebuild-pool-warm-2" {
		t.Fatalf("expected to claim pod 2, got %s", claimed.PodName)
	}

	// No standby replicas left
	st, _ = r.GetWarmPoolStatus("rebuild-pool")
	if st.AvailableReplicas != 0 {
		t.Fatalf("expected 0 available replicas after claim, got %d", st.AvailableReplicas)
	}

	// Now reconcile the pool to replenish replicas to desired 2
	st2, err := r.ReconcileWarmPool(ctx, "rebuild-pool", poolCR.Spec)
	if err != nil {
		t.Fatalf("ReconcileWarmPool replenish failed: %v", err)
	}
	if st2.AvailableReplicas != 2 {
		t.Fatalf("expected 2 available replicas after replenishment, got %d", st2.AvailableReplicas)
	}

	// Newly created pods must use index > 2 (e.g. rebuild-pool-warm-3 and 4)
	pods, err := memKube.ListPods(ctx, "cubepod-workloads", "cubepod.io/warmpool=rebuild-pool")
	if err != nil {
		t.Fatalf("ListPods failed: %v", err)
	}
	for _, p := range pods {
		if strings.HasSuffix(p.Name, "-warm-1") || strings.HasSuffix(p.Name, "-warm-2") {
			continue
		}
		// Any newly created pod should have index >= 3
		if !strings.HasSuffix(p.Name, "-warm-3") && !strings.HasSuffix(p.Name, "-warm-4") {
			t.Errorf("unexpected pod name created: %s", p.Name)
		}
	}
}

func TestMemoryKubeClient_ClaimPod_CAS(t *testing.T) {
	ctx := context.Background()
	memKube := controller.NewMemoryKubeClient()

	pod := controller.PodManifest{
		Name:      "test-standby-pod",
		Namespace: "cubepod-workloads",
		Labels: map[string]string{
			"cubepod.io/warmpool": "test-pool",
			"cubepod.io/claimed":  "false",
		},
	}
	if _, err := memKube.EnsurePod(ctx, pod); err != nil {
		t.Fatalf("EnsurePod failed: %v", err)
	}

	// 1. First claim succeeds
	err := memKube.ClaimPod(ctx, "cubepod-workloads", "test-standby-pod", "box-1")
	if err != nil {
		t.Fatalf("first ClaimPod failed: %v", err)
	}

	p, ok := memKube.GetPod("cubepod-workloads", "test-standby-pod")
	if !ok || p.Labels["cubepod.io/claimed"] != "true" || p.Labels["cubepod.io/claimed-by"] != "box-1" {
		t.Fatalf("expected pod claimed by box-1, got: %+v", p.Labels)
	}

	// 2. Second claim fails (CAS rejection)
	err2 := memKube.ClaimPod(ctx, "cubepod-workloads", "test-standby-pod", "box-2")
	if err2 == nil {
		t.Fatal("expected second ClaimPod to fail on already claimed pod")
	}

	// 3. Trying to claim pod without false label fails
	podUnlabeled := controller.PodManifest{
		Name:      "unlabeled-pod",
		Namespace: "cubepod-workloads",
		Labels:    map[string]string{},
	}
	_, _ = memKube.EnsurePod(ctx, podUnlabeled)
	err3 := memKube.ClaimPod(ctx, "cubepod-workloads", "unlabeled-pod", "box-3")
	if err3 == nil {
		t.Fatal("expected ClaimPod to fail on pod without claimed=false label")
	}
}

func TestReconciler_WarmPool_EnsurePodConflictClaimedNotAdopted(t *testing.T) {
	ctx := context.Background()
	memKube := controller.NewMemoryKubeClient()

	// Pre-populate an existing pod that was already created and claimed
	podName := "conflict-pool-warm-1"
	existingPod := controller.PodManifest{
		Name:      podName,
		Namespace: "cubepod-workloads",
		Labels: map[string]string{
			"cubepod.io/warmpool":   "conflict-pool",
			"cubepod.io/template":   "base-tpl",
			"cubepod.io/claimed":    "true",
			"cubepod.io/claimed-by": "prior-sandbox",
		},
	}
	if _, err := memKube.EnsurePod(ctx, existingPod); err != nil {
		t.Fatalf("pre-populating existing pod failed: %v", err)
	}

	r := controller.NewReconciler(
		controller.WithKubeClient(memKube),
		controller.WithNamespace("cubepod-workloads"),
	)

	// Reconcile warm pool with 1 replica: EnsurePod will hit 409 (already exists and claimed).
	// It must skip adopting the claimed pod, and continue iterating to create a replacement standby!
	st, err := r.ReconcileWarmPool(ctx, "conflict-pool", v1alpha1.PodWarmPoolSpec{
		TemplateRef: "base-tpl",
		Replicas:    1,
	})
	if err != nil {
		t.Fatalf("ReconcileWarmPool failed: %v", err)
	}

	// Replacement standby was created, reaching 1 available replica
	if st.AvailableReplicas != 1 {
		t.Fatalf("expected 1 available replica after replacement standby created, got %d", st.AvailableReplicas)
	}

	entries := r.GetWarmPoolEntries("conflict-pool")
	if len(entries) != 1 || entries[0].PodName != "conflict-pool-warm-2" {
		t.Fatalf("expected replacement entry conflict-pool-warm-2, got %+v", entries)
	}
}

type failingUpsertKubeClient struct {
	*controller.MemoryKubeClient
	failUpsert bool
}

func (f *failingUpsertKubeClient) UpsertPodWarmPool(ctx context.Context, pool v1alpha1.PodWarmPool) error {
	if f.failUpsert {
		return fmt.Errorf("injected UpsertPodWarmPool failure")
	}
	return f.MemoryKubeClient.UpsertPodWarmPool(ctx, pool)
}

func TestReconciler_WarmPool_PersistedFlagOnlyOnSuccess(t *testing.T) {
	ctx := context.Background()
	memKube := controller.NewMemoryKubeClient()
	failingKube := &failingUpsertKubeClient{
		MemoryKubeClient: memKube,
		failUpsert:       true,
	}

	r := controller.NewReconciler(
		controller.WithKubeClient(failingKube),
		controller.WithNamespace("cubepod-workloads"),
	)

	// 1. Upsert fails: pool should NOT be marked persisted
	_, err := r.ReconcileWarmPool(ctx, "fail-persist-pool", v1alpha1.PodWarmPoolSpec{
		TemplateRef: "base-tpl",
		Replicas:    1,
	})
	if err != nil {
		t.Fatalf("ReconcileWarmPool failed: %v", err)
	}

	// In memory client, pool should NOT be in WarmPools map yet
	if _, err := memKube.GetPodWarmPool(ctx, "cubepod-workloads", "fail-persist-pool"); err == nil {
		t.Fatal("expected pool not to be persisted in KubeClient when upsert failed")
	}

	// 2. Clear failure: next reconcile will retry Upsert and succeed
	failingKube.failUpsert = false
	_, err = r.ReconcileWarmPool(ctx, "fail-persist-pool", v1alpha1.PodWarmPoolSpec{
		TemplateRef: "base-tpl",
		Replicas:    1,
	})
	if err != nil {
		t.Fatalf("second ReconcileWarmPool failed: %v", err)
	}

	// Now it should be persisted
	if _, err := memKube.GetPodWarmPool(ctx, "cubepod-workloads", "fail-persist-pool"); err != nil {
		t.Fatalf("expected pool to be persisted after successful upsert: %v", err)
	}
}

func TestReconciler_SyncFromKube_RefreshesExistingPodBoxStatus(t *testing.T) {
	ctx := context.Background()
	memKube := controller.NewMemoryKubeClient()

	r := controller.NewReconciler(
		controller.WithKubeClient(memKube),
		controller.WithNamespace("cubepod-workloads"),
	)

	// 1. Create a box in memory with Running state
	initialSpec := v1alpha1.PodBoxSpec{
		TemplateRef:  "ubuntu:24.04",
		DesiredState: v1alpha1.DesiredStateRunning,
	}
	_, err := r.Reconcile(ctx, "refresh-box", initialSpec)
	if err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}

	b, ok := r.GetBox("refresh-box")
	if !ok || b.Phase != v1alpha1.PodBoxPhaseRunning {
		t.Fatalf("expected initial box in Running phase, got: %+v", b)
	}

	// 2. Gateway/external agent updates PodBox in K8s to Paused
	pausedBox := v1alpha1.PodBox{
		APIVersion: "cubepod.io/v1alpha1",
		Kind:       "PodBox",
		Metadata: v1alpha1.ObjectMeta{
			Name:      "refresh-box",
			Namespace: "cubepod-workloads",
		},
		Spec: v1alpha1.PodBoxSpec{
			TemplateRef:  "ubuntu:24.04",
			DesiredState: v1alpha1.DesiredStatePaused,
		},
		Status: v1alpha1.PodBoxStatus{
			Phase:   v1alpha1.PodBoxPhasePaused,
			PodName: "refresh-box",
		},
	}
	if err := memKube.UpsertPodBox(ctx, pausedBox); err != nil {
		t.Fatalf("UpsertPodBox failed: %v", err)
	}

	// 3. Controller runs SyncFromKube: MUST refresh the status in memory, not skip it!
	recovered, err := r.SyncFromKube(ctx)
	if err != nil {
		t.Fatalf("SyncFromKube failed: %v", err)
	}
	if recovered != 1 {
		t.Fatalf("expected 1 recovered box, got %d", recovered)
	}

	refreshed, ok := r.GetBox("refresh-box")
	if !ok {
		t.Fatal("expected refresh-box to exist in memory")
	}
	if refreshed.Phase != v1alpha1.PodBoxPhasePaused {
		t.Fatalf("expected refreshed phase to be Paused, got: %s", refreshed.Phase)
	}
	refreshedSpec, ok := r.GetBoxSpec("refresh-box")
	if !ok || refreshedSpec.DesiredState != v1alpha1.DesiredStatePaused {
		t.Fatalf("expected refreshed desired state Paused, got: %+v", refreshedSpec)
	}
}

func TestReconciler_ReapIdle_PersistsPauseToKubeAndPreservedOnSync(t *testing.T) {
	ctx := context.Background()
	memKube := controller.NewMemoryKubeClient()
	r := controller.NewReconciler(
		controller.WithKubeClient(memKube),
		controller.WithNamespace("cubepod-workloads"),
	)

	now := time.Now().UTC()
	past := now.Add(-120 * time.Second)

	spec := v1alpha1.PodBoxSpec{
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
		Lifecycle: v1alpha1.LifecyclePolicy{
			IdleTimeoutSeconds: 60,
		},
	}
	_, err := r.Reconcile(ctx, "idle-persist-box", spec)
	if err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}
	_ = r.TouchActivity("idle-persist-box", past)

	// Ensure initially Running in memKube
	initialKubeBox, err := memKube.GetPodBox(ctx, "cubepod-workloads", "idle-persist-box")
	if err != nil {
		t.Fatalf("GetPodBox failed: %v", err)
	}
	if initialKubeBox.Status.Phase != v1alpha1.PodBoxPhaseRunning {
		t.Fatalf("expected initial Kube phase Running, got %s", initialKubeBox.Status.Phase)
	}

	// Run ReapIdle: must pause sandbox and persist paused status to K8s
	paused, terminated := r.ReapIdle(ctx, now)
	if len(paused) != 1 || paused[0] != "idle-persist-box" {
		t.Fatalf("expected idle-persist-box to be paused, got: %v (terminated: %v)", paused, terminated)
	}

	// Verify K8s has updated paused status and DesiredStatePaused
	kBox, err := memKube.GetPodBox(ctx, "cubepod-workloads", "idle-persist-box")
	if err != nil {
		t.Fatalf("GetPodBox after ReapIdle failed: %v", err)
	}
	if kBox.Status.Phase != v1alpha1.PodBoxPhasePaused {
		t.Fatalf("expected K8s status to be Paused, got: %s", kBox.Status.Phase)
	}
	if kBox.Spec.DesiredState != v1alpha1.DesiredStatePaused {
		t.Fatalf("expected K8s spec desired state to be Paused, got: %s", kBox.Spec.DesiredState)
	}

	// On next tick, SyncFromKube runs: MUST NOT overwrite paused state back to Running!
	recovered, err := r.SyncFromKube(ctx)
	if err != nil {
		t.Fatalf("SyncFromKube failed: %v", err)
	}
	if recovered != 1 {
		t.Fatalf("expected 1 recovered box, got %d", recovered)
	}

	box, ok := r.GetBox("idle-persist-box")
	if !ok {
		t.Fatal("expected idle-persist-box in memory")
	}
	if box.Phase != v1alpha1.PodBoxPhasePaused {
		t.Fatalf("expected box phase to remain Paused after SyncFromKube, got %s", box.Phase)
	}
}

func TestReconciler_SyncFromKube_StaleListDeletionWindow(t *testing.T) {
	ctx := context.Background()
	memKube := controller.NewMemoryKubeClient()
	r := controller.NewReconciler(
		controller.WithKubeClient(memKube),
		controller.WithNamespace("cubepod-workloads"),
	)

	poolSpec := v1alpha1.PodWarmPoolSpec{
		TemplateRef: "base-tpl",
		Replicas:    2,
	}
	_, err := r.ReconcileWarmPool(ctx, "grace-pool", poolSpec)
	if err != nil {
		t.Fatalf("ReconcileWarmPool failed: %v", err)
	}

	// Delete from Kubernetes (stale snapshot where pool is missing)
	if err := memKube.DeletePodWarmPool(ctx, "cubepod-workloads", "grace-pool"); err != nil {
		t.Fatalf("DeletePodWarmPool failed: %v", err)
	}

	// 1. Fresh pool (< 10s old): SyncFromKube must NOT delete it
	_, err = r.SyncFromKube(ctx)
	if err != nil {
		t.Fatalf("SyncFromKube failed: %v", err)
	}
	if _, exists := r.GetWarmPoolSpecs()["grace-pool"]; !exists {
		t.Fatal("expected grace-pool to be protected from deletion within 10s grace window")
	}

	// 2. Set createdAt to > 10s ago: SyncFromKube should now delete it
	r.SetPoolCreatedAt("grace-pool", time.Now().Add(-15*time.Second))
	_, err = r.SyncFromKube(ctx)
	if err != nil {
		t.Fatalf("second SyncFromKube failed: %v", err)
	}
	if _, exists := r.GetWarmPoolSpecs()["grace-pool"]; exists {
		t.Fatal("expected grace-pool to be deleted after 10s grace window expired")
	}
}

func TestReconciler_ClaimWarmPod_CASFailureMarksOtherReplica(t *testing.T) {
	ctx := context.Background()
	memKube := controller.NewMemoryKubeClient()

	failingKube := &failingPatchKubeClient{
		MemoryKubeClient: memKube,
		failPodNames:     make(map[string]bool),
	}

	r := controller.NewReconciler(
		controller.WithKubeClient(failingKube),
		controller.WithNamespace("cubepod-workloads"),
	)

	_, err := r.ReconcileWarmPool(ctx, "cas-test-pool", v1alpha1.PodWarmPoolSpec{
		TemplateRef: "base-tpl",
		Replicas:    2,
	})
	if err != nil {
		t.Fatalf("ReconcileWarmPool failed: %v", err)
	}

	entries := r.GetWarmPoolEntries("cas-test-pool")
	if len(entries) != 2 {
		t.Fatalf("expected 2 warm pool entries, got %d", len(entries))
	}

	pod1 := entries[0].PodName
	pod2 := entries[1].PodName

	// Inject CAS failure on first pod
	failingKube.failPodNames[pod1] = true

	claimed, err := r.ClaimWarmPod(ctx, "cas-test-pool", "claimer-box")
	if err != nil {
		t.Fatalf("ClaimWarmPod failed: %v", err)
	}
	if claimed.PodName != pod2 {
		t.Fatalf("expected pod2 to be claimed, got: %s", claimed.PodName)
	}

	// Available replicas should now be 0 (pod1 marked Claimed by other replica, pod2 claimed by claimer-box)
	st, ok := r.GetWarmPoolStatus("cas-test-pool")
	if !ok || st.AvailableReplicas != 0 {
		t.Fatalf("expected 0 available replicas, got %d", st.AvailableReplicas)
	}
}

func TestReconciler_ClaimWarmPod_TransientErrorLeavesUnclaimedForRetry(t *testing.T) {
	ctx := context.Background()
	memKube := controller.NewMemoryKubeClient()

	failingKube := &failingPatchKubeClient{
		MemoryKubeClient: memKube,
		failPodNames:     make(map[string]bool),
		transientError:   true,
	}

	r := controller.NewReconciler(
		controller.WithKubeClient(failingKube),
		controller.WithNamespace("cubepod-workloads"),
	)

	_, err := r.ReconcileWarmPool(ctx, "transient-pool", v1alpha1.PodWarmPoolSpec{
		TemplateRef: "base-tpl",
		Replicas:    2,
	})
	if err != nil {
		t.Fatalf("ReconcileWarmPool failed: %v", err)
	}

	entries := r.GetWarmPoolEntries("transient-pool")
	if len(entries) != 2 {
		t.Fatalf("expected 2 warm pool entries, got %d", len(entries))
	}

	pod1 := entries[0].PodName
	pod2 := entries[1].PodName

	// Inject transient failure on pod1 (NOT ErrCASConflict)
	failingKube.failPodNames[pod1] = true

	claimed, err := r.ClaimWarmPod(ctx, "transient-pool", "claimer-box")
	if err != nil {
		t.Fatalf("ClaimWarmPod failed: %v", err)
	}
	if claimed.PodName != pod2 {
		t.Fatalf("expected pod2 to be claimed, got: %s", claimed.PodName)
	}

	// Transient error on pod1 leaves it unclaimed in memory for future retry!
	st, ok := r.GetWarmPoolStatus("transient-pool")
	if !ok || st.AvailableReplicas != 1 {
		t.Fatalf("expected 1 available replica remaining (pod1 unclaimed for retry), got %d", st.AvailableReplicas)
	}
}

type mockCustomKubeClient struct {
	*controller.MemoryKubeClient
	failListPods  bool
	emptyListPods bool
	failUpsertBox bool
}

func (m *mockCustomKubeClient) ListPods(ctx context.Context, ns, selector string) ([]controller.PodManifest, error) {
	if m.failListPods {
		return nil, fmt.Errorf("injected ListPods failure")
	}
	if m.emptyListPods {
		return []controller.PodManifest{}, nil
	}
	return m.MemoryKubeClient.ListPods(ctx, ns, selector)
}

func (m *mockCustomKubeClient) UpsertPodBox(ctx context.Context, box v1alpha1.PodBox) error {
	if m.failUpsertBox {
		return fmt.Errorf("injected UpsertPodBox failure")
	}
	return m.MemoryKubeClient.UpsertPodBox(ctx, box)
}

func TestReconciler_WarmPool_409AdoptUnclaimed(t *testing.T) {
	ctx := context.Background()
	memKube := controller.NewMemoryKubeClient()

	// Pre-populate an existing pod that was created and is unclaimed
	podName := "adopt-pool-warm-1"
	existingPod := controller.PodManifest{
		Name:      podName,
		Namespace: "cubepod-workloads",
		Labels: map[string]string{
			"cubepod.io/warmpool":   "adopt-pool",
			"cubepod.io/template":   "base-tpl",
			"cubepod.io/claimed":    "false",
			"cubepod.io/claimed-by": "",
			"custom.label/key":      "custom-val",
		},
	}
	if _, err := memKube.EnsurePod(ctx, existingPod); err != nil {
		t.Fatalf("EnsurePod failed: %v", err)
	}

	r := controller.NewReconciler(
		controller.WithKubeClient(memKube),
		controller.WithNamespace("cubepod-workloads"),
	)

	st, err := r.ReconcileWarmPool(ctx, "adopt-pool", v1alpha1.PodWarmPoolSpec{
		TemplateRef: "base-tpl",
		Replicas:    1,
	})
	if err != nil {
		t.Fatalf("ReconcileWarmPool failed: %v", err)
	}

	if st.AvailableReplicas != 1 {
		t.Fatalf("expected 1 available replica adopted, got %d", st.AvailableReplicas)
	}

	entries := r.GetWarmPoolEntries("adopt-pool")
	if len(entries) != 1 || entries[0].PodName != podName {
		t.Fatalf("expected adopted entry %s, got: %+v", podName, entries)
	}
	if entries[0].PodManifest.Labels["custom.label/key"] != "custom-val" {
		t.Fatalf("expected copied labels, got: %+v", entries[0].PodManifest.Labels)
	}
}

func TestReconciler_WarmPool_409ListPodsError(t *testing.T) {
	ctx := context.Background()
	memKube := controller.NewMemoryKubeClient()
	customKube := &mockCustomKubeClient{
		MemoryKubeClient: memKube,
		failListPods:     true,
	}

	// Pre-populate pod so EnsurePod returns 409
	podName := "list-err-pool-warm-1"
	_ = memKube.Pods
	if _, err := memKube.EnsurePod(ctx, controller.PodManifest{
		Name:      podName,
		Namespace: "cubepod-workloads",
	}); err != nil {
		t.Fatalf("EnsurePod failed: %v", err)
	}

	r := controller.NewReconciler(
		controller.WithKubeClient(customKube),
		controller.WithNamespace("cubepod-workloads"),
	)

	// In the creation loop, warm-1 hits 409, ListPods fails -> warning, continue without appending entry.
	// warm-2 does not exist, so EnsurePod succeeds -> 1 available replica.
	st, err := r.ReconcileWarmPool(ctx, "list-err-pool", v1alpha1.PodWarmPoolSpec{
		TemplateRef: "base-tpl",
		Replicas:    1,
	})
	if err != nil {
		t.Fatalf("ReconcileWarmPool failed: %v", err)
	}
	if st.AvailableReplicas != 1 {
		t.Fatalf("expected 1 available replica from warm-2, got %d", st.AvailableReplicas)
	}
	entries := r.GetWarmPoolEntries("list-err-pool")
	if len(entries) != 1 || entries[0].PodName != "list-err-pool-warm-2" {
		t.Fatalf("expected entry to be warm-2, got: %+v", entries)
	}
}

func TestReconciler_WarmPool_409PodNotFoundInList(t *testing.T) {
	ctx := context.Background()
	memKube := controller.NewMemoryKubeClient()
	customKube := &mockCustomKubeClient{
		MemoryKubeClient: memKube,
		emptyListPods:    true,
	}

	podName := "missing-pod-pool-warm-1"
	if _, err := memKube.EnsurePod(ctx, controller.PodManifest{
		Name:      podName,
		Namespace: "cubepod-workloads",
	}); err != nil {
		t.Fatalf("EnsurePod failed: %v", err)
	}

	r := controller.NewReconciler(
		controller.WithKubeClient(customKube),
		controller.WithNamespace("cubepod-workloads"),
	)

	// warm-1 hits 409, pod not found in list -> continue without appending entry.
	// warm-2 succeeds -> 1 available replica.
	st, err := r.ReconcileWarmPool(ctx, "missing-pod-pool", v1alpha1.PodWarmPoolSpec{
		TemplateRef: "base-tpl",
		Replicas:    1,
	})
	if err != nil {
		t.Fatalf("ReconcileWarmPool failed: %v", err)
	}
	if st.AvailableReplicas != 1 {
		t.Fatalf("expected 1 available replica from warm-2, got %d", st.AvailableReplicas)
	}
}

func TestReconciler_ReapIdle_RollbackOnUpsertPodBoxError(t *testing.T) {
	ctx := context.Background()
	memKube := controller.NewMemoryKubeClient()
	customKube := &mockCustomKubeClient{
		MemoryKubeClient: memKube,
		failUpsertBox:    false, // start normal
	}

	r := controller.NewReconciler(
		controller.WithKubeClient(customKube),
		controller.WithNamespace("cubepod-workloads"),
	)
	r.RegisterTemplate("base-tpl", sampleTemplate())

	boxSpec := v1alpha1.PodBoxSpec{
		TemplateRef:  "base-tpl",
		DesiredState: v1alpha1.DesiredStateRunning,
		Lifecycle: v1alpha1.LifecyclePolicy{
			IdleTimeoutSeconds: 30,
		},
	}
	_, err := r.Reconcile(ctx, "idle-fail-box", boxSpec)
	if err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}

	// Now make UpsertPodBox fail
	customKube.failUpsertBox = true

	now := time.Now().UTC().Add(60 * time.Second)
	paused, _ := r.ReapIdle(ctx, now)

	// Upsert failed, so paused list must be empty and in-memory box must remain Running!
	if len(paused) != 0 {
		t.Fatalf("expected 0 paused boxes on Upsert failure, got %v", paused)
	}

	box, ok := r.GetBox("idle-fail-box")
	if !ok {
		t.Fatal("box not found")
	}
	if box.Phase != v1alpha1.PodBoxPhaseRunning {
		t.Fatalf("expected box to remain Running after rollback, got %s", box.Phase)
	}
}

func TestReconciler_SyncFromKube_UnpersistedPoolCleanupAfter10s(t *testing.T) {
	ctx := context.Background()
	memKube := controller.NewMemoryKubeClient()
	failingKube := &failingUpsertKubeClient{
		MemoryKubeClient: memKube,
		failUpsert:       true, // fail persistence to K8s
	}

	r := controller.NewReconciler(
		controller.WithKubeClient(failingKube),
		controller.WithNamespace("cubepod-workloads"),
	)

	_, err := r.ReconcileWarmPool(ctx, "unpersisted-pool", v1alpha1.PodWarmPoolSpec{
		TemplateRef: "base-tpl",
		Replicas:    2,
	})
	if err != nil {
		t.Fatalf("ReconcileWarmPool failed: %v", err)
	}

	// 1. Fresh unpersisted pool (<10s old): SyncFromKube must NOT delete it
	_, err = r.SyncFromKube(ctx)
	if err != nil {
		t.Fatalf("SyncFromKube failed: %v", err)
	}
	if _, exists := r.GetWarmPoolSpecs()["unpersisted-pool"]; !exists {
		t.Fatal("expected unpersisted-pool to be kept within 10s window")
	}

	// 2. Pool older than 10s: SyncFromKube must delete it and clean up resources
	r.SetPoolCreatedAt("unpersisted-pool", time.Now().Add(-15*time.Second))
	_, err = r.SyncFromKube(ctx)
	if err != nil {
		t.Fatalf("SyncFromKube failed: %v", err)
	}
	if _, exists := r.GetWarmPoolSpecs()["unpersisted-pool"]; exists {
		t.Fatal("expected unpersisted-pool to be deleted after 10s expiration")
	}
}

func TestReconciler_WarmCounter_RecoveryFromPausedPodBoxPVCNames(t *testing.T) {
	ctx := context.Background()
	memKube := controller.NewMemoryKubeClient()

	// 1. Pre-populate a paused PodBox in Kubernetes: PodName is cleared, but Rootfs/Workspace PVCs have warm index 12
	pausedBox := v1alpha1.PodBox{
		APIVersion: "cubepod.io/v1alpha1",
		Kind:       "PodBox",
		Metadata: v1alpha1.ObjectMeta{
			Name:      "sb-paused-123",
			Namespace: "cubepod-workloads",
		},
		Spec: v1alpha1.PodBoxSpec{
			DesiredState: v1alpha1.DesiredStatePaused,
			WarmPoolRef:  "test-pool",
		},
		Status: v1alpha1.PodBoxStatus{
			Phase:            v1alpha1.PodBoxPhasePaused,
			PodName:          "", // cleared on pause!
			RootfsPVCName:    "test-pool-warm-12-rootfs-pvc",
			WorkspacePVCName: "test-pool-warm-12-workspace-pvc",
		},
	}
	if err := memKube.UpsertPodBox(ctx, pausedBox); err != nil {
		t.Fatalf("failed to upsert paused PodBox: %v", err)
	}

	r := controller.NewReconciler(
		controller.WithKubeClient(memKube),
		controller.WithNamespace("cubepod-workloads"),
	)

	// 2. SyncFromKube must recover warmCounter from RootfsPVCName and WorkspacePVCName
	recovered, err := r.SyncFromKube(ctx)
	if err != nil {
		t.Fatalf("SyncFromKube failed: %v", err)
	}
	if recovered != 1 {
		t.Fatalf("expected 1 recovered box, got %d", recovered)
	}
	if r.WarmCounter() != 12 {
		t.Fatalf("expected warmCounter to advance to 12 from paused PodBox PVC names, got %d", r.WarmCounter())
	}

	// 3. Scaling up must allocate index 13, avoiding collision with index 12
	_, err = r.ReconcileWarmPool(ctx, "test-pool", v1alpha1.PodWarmPoolSpec{
		TemplateRef: "base-tpl",
		Replicas:    1,
	})
	if err != nil {
		t.Fatalf("ReconcileWarmPool failed: %v", err)
	}

	entries := r.GetWarmPoolEntries("test-pool")
	if len(entries) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(entries))
	}
	if entries[0].ID != "test-pool-warm-13" {
		t.Fatalf("expected entryID test-pool-warm-13, got: %s", entries[0].ID)
	}
}

func TestReconciler_WarmPool_ScaleUpAvoidsBoxPVCConflict(t *testing.T) {
	ctx := context.Background()
	memKube := controller.NewMemoryKubeClient()

	r := controller.NewReconciler(
		controller.WithKubeClient(memKube),
		controller.WithNamespace("cubepod-workloads"),
	)
	r.RegisterTemplate("base-tpl", sampleTemplate())

	// Create a warm pool with 1 replica (index 1)
	_, err := r.ReconcileWarmPool(ctx, "test-pool", v1alpha1.PodWarmPoolSpec{
		TemplateRef: "base-tpl",
		Replicas:    1,
	})
	if err != nil {
		t.Fatalf("ReconcileWarmPool failed: %v", err)
	}

	// Reconcile sandbox-1 with WarmPoolRef to claim index 1
	boxStatus, err := r.Reconcile(ctx, "sandbox-1", v1alpha1.PodBoxSpec{
		TemplateRef:      "base-tpl",
		WarmPoolRef:      "test-pool",
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
	})
	if err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}
	if boxStatus.RootfsPVCName != "test-pool-warm-1-rootfs-pvc" {
		t.Fatalf("unexpected rootfs PVC: %s", boxStatus.RootfsPVCName)
	}

	// Pause sandbox-1: PodName is cleared
	_, err = r.Pause(ctx, "sandbox-1")
	if err != nil {
		t.Fatalf("Pause failed: %v", err)
	}

	// Now scale up test-pool to 1 replica; it must not collide with index 1
	_, err = r.ReconcileWarmPool(ctx, "test-pool", v1alpha1.PodWarmPoolSpec{
		TemplateRef: "base-tpl",
		Replicas:    1,
	})
	if err != nil {
		t.Fatalf("ReconcileWarmPool scale-up failed: %v", err)
	}

	entries := r.GetWarmPoolEntries("test-pool")
	var availEntry *controller.WarmPodEntry
	for _, e := range entries {
		if !e.Claimed {
			availEntry = e
			break
		}
	}
	if availEntry == nil {
		t.Fatal("expected available entry after scale-up")
	}
	if availEntry.ID != "test-pool-warm-2" {
		t.Fatalf("expected entryID test-pool-warm-2, got: %s", availEntry.ID)
	}
}

func envValue(envs []controller.EnvVar, name string) (string, bool) {
	for _, e := range envs {
		if e.Name == name {
			return e.Value, true
		}
	}
	return "", false
}

func TestReconcile_EgressSecretLifecycle(t *testing.T) {
	ctx := context.Background()
	customCA, err := egress.NewCA()
	if err != nil {
		t.Fatalf("NewCA failed: %v", err)
	}
	memKube := controller.NewMemoryKubeClient()
	r := controller.NewReconciler(
		controller.WithKubeClient(memKube),
		controller.WithEgressCA(customCA),
	)

	tpl := sampleTemplate()
	tpl.Egress.Enabled = true
	r.RegisterTemplate("egress-tpl", tpl)

	spec := v1alpha1.PodBoxSpec{
		TemplateRef:      "egress-tpl",
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
		NetworkPolicy: &v1alpha1.NetworkPolicySpec{
			DefaultAction: v1alpha1.NetworkDefaultDeny,
			AllowHosts:    []string{"api.github.com"},
			UpstreamProxy: "http://upstream-proxy.internal:3128",
			SecretBindings: []v1alpha1.SecretBinding{
				{
					EnvName:      "GITHUB_TOKEN",
					Placeholder:  "cpodref_TOKEN123",
					AllowedHosts: []string{"api.github.com"},
				},
			},
		},
	}

	const boxName = "egress-lifecycle-box"
	if _, err := r.Reconcile(ctx, boxName, spec); err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}

	// 1. Verify <box>-egress-mtls Secret contents
	mtlsSec, err := memKube.GetSecret(ctx, "cubepod-workloads", boxName+"-egress-mtls")
	if err != nil {
		t.Fatalf("expected egress-mtls secret: %v", err)
	}
	for _, key := range []string{"tls.crt", "tls.key", "ca.crt", "mitm-ca.crt", "mitm-ca.key", "policy.json"} {
		if len(mtlsSec.Data[key]) == 0 {
			t.Fatalf("expected non-empty %q in %s-egress-mtls", key, boxName)
		}
	}

	verifiedID, err := customCA.VerifySandboxCert(mtlsSec.Data["tls.crt"])
	if err != nil || verifiedID != boxName {
		t.Fatalf("VerifySandboxCert = (%q, %v); want (%q, nil)", verifiedID, err, boxName)
	}
	if string(mtlsSec.Data["ca.crt"]) != string(customCA.CACertPEM()) {
		t.Fatal("ca.crt in egress-mtls does not match configured EgressCA")
	}
	mitmCA, err := egress.LoadCA(mtlsSec.Data["mitm-ca.crt"], mtlsSec.Data["mitm-ca.key"])
	if err != nil {
		t.Fatalf("egress.LoadCA failed for generated MITM CA: %v", err)
	}
	if _, _, err := mitmCA.MintSandboxCert("test-leaf", time.Hour); err != nil {
		t.Fatalf("MITM CA failed to mint cert: %v", err)
	}
	var parsedPolicy v1alpha1.NetworkPolicySpec
	if err := json.Unmarshal(mtlsSec.Data["policy.json"], &parsedPolicy); err != nil {
		t.Fatalf("failed to unmarshal policy.json: %v", err)
	}
	if parsedPolicy.DefaultAction != v1alpha1.NetworkDefaultDeny || parsedPolicy.UpstreamProxy != "http://upstream-proxy.internal:3128" {
		t.Fatalf("unexpected parsed policy.json: %+v", parsedPolicy)
	}

	// 2. Verify <box>-egress-ca Secret contains ONLY mitm-ca.crt (never private keys)
	caSec, err := memKube.GetSecret(ctx, "cubepod-workloads", boxName+"-egress-ca")
	if err != nil {
		t.Fatalf("expected egress-ca secret: %v", err)
	}
	if len(caSec.Data) != 1 || string(caSec.Data["mitm-ca.crt"]) != string(mtlsSec.Data["mitm-ca.crt"]) {
		t.Fatalf("expected egress-ca secret to contain only mitm-ca.crt, got keys=%v", caSec.Data)
	}
	if _, leaked := caSec.Data["mitm-ca.key"]; leaked {
		t.Fatal("mitm-ca.key must NEVER be present in egress-ca secret")
	}
	if _, leaked := caSec.Data["tls.key"]; leaked {
		t.Fatal("tls.key must NEVER be present in egress-ca secret")
	}

	// 3. Verify PodManifest wiring
	pod, ok := memKube.GetPod("cubepod-workloads", boxName)
	if !ok {
		t.Fatal("expected Pod manifest in MemoryKubeClient")
	}
	if len(pod.Containers) != 2 {
		t.Fatalf("expected 2 containers, got %d", len(pod.Containers))
	}
	mainC, egressC := pod.Containers[0], pod.Containers[1]

	var sandboxMountedCA, sandboxMountedMTLS bool
	for _, vm := range mainC.VolumeMounts {
		if vm.Name == "egress-ca" && vm.MountPath == "/etc/cubepod/ca" && vm.ReadOnly {
			sandboxMountedCA = true
		}
		if vm.Name == "egress-mtls" || vm.MountPath == "/etc/cubepod/certs" {
			sandboxMountedMTLS = true
		}
	}
	if !sandboxMountedCA {
		t.Fatal("expected sandbox container to mount egress-ca read-only at /etc/cubepod/ca")
	}
	if sandboxMountedMTLS {
		t.Fatal("sandbox container must NOT mount egress-mtls")
	}
	for k, want := range map[string]string{
		"NODE_EXTRA_CA_CERTS":   "/etc/cubepod/ca/mitm-ca.crt",
		"CUBEPOD_EXTRA_CA_CERT": "/etc/cubepod/ca/mitm-ca.crt",
		"HTTP_PROXY":            "http://127.0.0.1:18080",
		"HTTPS_PROXY":           "http://127.0.0.1:18080",
		"NO_PROXY":              "127.0.0.1,localhost",
	} {
		if got, exists := envValue(mainC.Env, k); !exists || got != want {
			t.Fatalf("sandbox env %s = (%q, %v); want (%q, true)", k, got, exists, want)
		}
	}

	for k, want := range map[string]string{
		"CUBEPOD_POLICY_FILE":    "/etc/cubepod/certs/policy.json",
		"CUBEPOD_MITM_CA_CERT":   "/etc/cubepod/certs/mitm-ca.crt",
		"CUBEPOD_MITM_CA_KEY":    "/etc/cubepod/certs/mitm-ca.key",
		"CUBEPOD_UPSTREAM_PROXY": "http://upstream-proxy.internal:3128",
	} {
		if got, exists := envValue(egressC.Env, k); !exists || got != want {
			t.Fatalf("egress env %s = (%q, %v); want (%q, true)", k, got, exists, want)
		}
	}

	// 4. Pause retains valid (non-expiring) egress Secrets across Pause/Resume
	if _, err := r.Pause(ctx, boxName); err != nil {
		t.Fatalf("Pause failed: %v", err)
	}
	if _, err := memKube.GetSecret(ctx, "cubepod-workloads", boxName+"-egress-mtls"); err != nil {
		t.Fatalf("expected egress-mtls secret to be retained on Pause: %v", err)
	}
	if _, err := memKube.GetSecret(ctx, "cubepod-workloads", boxName+"-egress-ca"); err != nil {
		t.Fatalf("expected egress-ca secret to be retained on Pause: %v", err)
	}

	// 5. Resume reuses valid certs while updating policy.json when NetworkPolicy changes
	spec.DesiredState = v1alpha1.DesiredStateRunning
	spec.NetworkPolicy = nil
	if _, err := r.Reconcile(ctx, boxName, spec); err != nil {
		t.Fatalf("Resume failed: %v", err)
	}
	mtlsResumed, err := memKube.GetSecret(ctx, "cubepod-workloads", boxName+"-egress-mtls")
	if err != nil {
		t.Fatalf("expected egress-mtls secret present on resume: %v", err)
	}
	if string(mtlsResumed.Data["policy.json"]) != "{}" {
		t.Fatalf("expected default policy.json {}, got %q", string(mtlsResumed.Data["policy.json"]))
	}
	if !bytes.Equal(mtlsResumed.Data["tls.crt"], mtlsSec.Data["tls.crt"]) {
		t.Fatal("expected valid tls.crt to be reused across Pause/Resume")
	}
	if !bytes.Equal(mtlsResumed.Data["mitm-ca.crt"], mtlsSec.Data["mitm-ca.crt"]) {
		t.Fatal("expected valid mitm-ca.crt to be reused across Pause/Resume")
	}
	if _, err := memKube.GetSecret(ctx, "cubepod-workloads", boxName+"-egress-ca"); err != nil {
		t.Fatalf("expected egress-ca secret present on resume: %v", err)
	}

	// 6. DeleteBox garbage-collects both Secrets even when deleteVolumes is false
	if err := r.DeleteBox(ctx, boxName, false); err != nil {
		t.Fatalf("DeleteBox failed: %v", err)
	}
	if _, err := memKube.GetSecret(ctx, "cubepod-workloads", boxName+"-egress-mtls"); err == nil {
		t.Fatal("expected egress-mtls secret deleted on DeleteBox")
	}
	if _, err := memKube.GetSecret(ctx, "cubepod-workloads", boxName+"-egress-ca"); err == nil {
		t.Fatal("expected egress-ca secret deleted on DeleteBox")
	}
}

func TestForkSandboxWithRootfsGeneration2(t *testing.T) {
	ctx := context.Background()
	memKube := controller.NewMemoryKubeClient()
	r1 := controller.NewReconciler(controller.WithKubeClient(memKube))
	r1.RegisterTemplate("ubuntu-node", sampleTemplate())

	parentSpec := v1alpha1.PodBoxSpec{
		TemplateRef:      "ubuntu-node",
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
	}
	if _, err := r1.Reconcile(ctx, "parent-gen", parentSpec); err != nil {
		t.Fatalf("initial parent reconcile failed: %v", err)
	}
	parentSpec.RootfsGeneration = 2
	if _, err := r1.Reconcile(ctx, "parent-gen", parentSpec); err != nil {
		t.Fatalf("gen2 parent reconcile failed: %v", err)
	}

	// Also verify resolution works from a second stateless Reconciler instance via GetPodBox.
	r2 := controller.NewReconciler(controller.WithKubeClient(memKube))
	childSpec := v1alpha1.PodBoxSpec{
		TemplateRef:      "ubuntu-node",
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
		ForkFrom:         &v1alpha1.ForkSource{PodBoxName: "parent-gen"},
	}
	if _, err := r2.Reconcile(ctx, "child-gen", childSpec); err != nil {
		t.Fatalf("child fork reconcile failed: %v", err)
	}

	childRootPVC, ok := memKube.GetPVC("cubepod-workloads", "child-gen-rootfs-pvc")
	if !ok {
		t.Fatal("expected child-gen-rootfs-pvc")
	}
	if childRootPVC.DataSourcePVC != "parent-gen-rootfs-gen2-pvc" {
		t.Fatalf("child rootfs DataSourcePVC = %q; want %q", childRootPVC.DataSourcePVC, "parent-gen-rootfs-gen2-pvc")
	}
	childWsPVC, ok := memKube.GetPVC("cubepod-workloads", "child-gen-workspace-pvc")
	if !ok {
		t.Fatal("expected child-gen-workspace-pvc")
	}
	if childWsPVC.DataSourcePVC != "parent-gen-workspace-pvc" {
		t.Fatalf("child workspace DataSourcePVC = %q; want %q", childWsPVC.DataSourcePVC, "parent-gen-workspace-pvc")
	}
}

func TestReconcile_PodBoxStatelessAnnotations(t *testing.T) {
	ctx := context.Background()
	memKube := controller.NewMemoryKubeClient()
	r := controller.NewReconciler(controller.WithKubeClient(memKube))
	r.RegisterTemplate("python-312", sampleTemplate())

	parentSpec := v1alpha1.PodBoxSpec{
		TemplateRef:      "python-312",
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 2,
	}
	if _, err := r.Reconcile(ctx, "ann-parent", parentSpec); err != nil {
		t.Fatalf("Reconcile parent failed: %v", err)
	}

	parentBox, err := memKube.GetPodBox(ctx, "cubepod-workloads", "ann-parent")
	if err != nil {
		t.Fatalf("GetPodBox failed: %v", err)
	}
	if got := parentBox.Metadata.Annotations["cubepod.io/template-id"]; got != "python-312" {
		t.Fatalf("template-id = %q; want python-312", got)
	}
	if got := parentBox.Metadata.Annotations["cubepod.io/rootfs-generation"]; got != "2" {
		t.Fatalf("rootfs-generation = %q; want 2", got)
	}
	if _, hasFork := parentBox.Metadata.Annotations["cubepod.io/forked-from"]; hasFork {
		t.Fatalf("non-forked box should not have cubepod.io/forked-from annotation")
	}

	// Simulate Gateway adding custom annotations on the PodBox and verify controller preserves them.
	parentBox.Metadata.Annotations["cubepod.io/timeout-seconds"] = "600"
	parentBox.Metadata.Annotations["cubepod.io/metadata-owner"] = "agent-1"
	if err := memKube.UpsertPodBox(ctx, *parentBox); err != nil {
		t.Fatalf("UpsertPodBox failed: %v", err)
	}
	if _, err := r.Pause(ctx, "ann-parent"); err != nil {
		t.Fatalf("Pause failed: %v", err)
	}
	pausedBox, err := memKube.GetPodBox(ctx, "cubepod-workloads", "ann-parent")
	if err != nil {
		t.Fatalf("GetPodBox after Pause failed: %v", err)
	}
	if pausedBox.Metadata.Annotations["cubepod.io/timeout-seconds"] != "600" ||
		pausedBox.Metadata.Annotations["cubepod.io/metadata-owner"] != "agent-1" {
		t.Fatalf("expected custom Gateway annotations preserved after Pause, got %v", pausedBox.Metadata.Annotations)
	}

	// Verify forked child persists cubepod.io/forked-from.
	childSpec := v1alpha1.PodBoxSpec{
		TemplateRef:      "python-312",
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
		ForkFrom:         &v1alpha1.ForkSource{PodBoxName: "ann-parent"},
	}
	if _, err := r.Reconcile(ctx, "ann-child", childSpec); err != nil {
		t.Fatalf("Reconcile child failed: %v", err)
	}
	childBox, err := memKube.GetPodBox(ctx, "cubepod-workloads", "ann-child")
	if err != nil {
		t.Fatalf("GetPodBox child failed: %v", err)
	}
	if got := childBox.Metadata.Annotations["cubepod.io/forked-from"]; got != "ann-parent" {
		t.Fatalf("forked-from = %q; want ann-parent", got)
	}
	if got := childBox.Metadata.Annotations["cubepod.io/template-id"]; got != "python-312" {
		t.Fatalf("child template-id = %q; want python-312", got)
	}
	if got := childBox.Metadata.Annotations["cubepod.io/rootfs-generation"]; got != "1" {
		t.Fatalf("child rootfs-generation = %q; want 1", got)
	}
}

func TestReconciler_VolumeKeyPersistenceAndWarmPoolSkip(t *testing.T) {
	ctx := context.Background()
	memKube := controller.NewMemoryKubeClient()
	r := controller.NewReconciler(
		controller.WithKubeClient(memKube),
		controller.WithVolumeMode("Filesystem"),
	)

	r.RegisterTemplate("python-312", v1alpha1.PodTemplateSpec{
		Image: "python:3.12",
		Storage: v1alpha1.StorageSpec{
			StorageClassName: "local-path",
			RootfsSize:       "5Gi",
			WorkspaceSize:    "10Gi",
		},
	})

	// Pre-populate a warm pool with 1 ready standby entry.
	poolSpec := v1alpha1.PodWarmPoolSpec{
		TemplateRef: "python-312",
		Replicas:    1,
	}
	if _, err := r.ReconcileWarmPool(ctx, "fast-pool", poolSpec); err != nil {
		t.Fatalf("ReconcileWarmPool failed: %v", err)
	}

	// Reconcile box-1 with BOTH WarmPoolRef and VolumeKey: warmpool must be skipped
	// and workspace PVC must be deterministic from VolumeKey.
	volKey := "Workspace_Alpha/Agent-7"
	spec1 := v1alpha1.PodBoxSpec{
		TemplateRef:      "python-312",
		WarmPoolRef:      "fast-pool",
		VolumeKey:        volKey,
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
	}
	st1, err := r.Reconcile(ctx, "cpod-vol-1", spec1)
	if err != nil {
		t.Fatalf("Reconcile box-1 failed: %v", err)
	}
	wantWSPVC := controller.WorkspacePVCName("cpod-vol-1", spec1)
	if wantWSPVC != "workspace-alpha-agent-7-workspace-pvc" {
		t.Fatalf("unexpected deterministic PVC name: %q", wantWSPVC)
	}
	if st1.WorkspacePVCName != wantWSPVC {
		t.Fatalf("st1.WorkspacePVCName = %q; want %q", st1.WorkspacePVCName, wantWSPVC)
	}
	if st1.Reason == "WarmPoolClaimed" {
		t.Fatalf("expected WarmPool claim to be skipped when VolumeKey is set, got reason=%q", st1.Reason)
	}
	if poolStatus, err := r.ReconcileWarmPool(ctx, "fast-pool", poolSpec); err != nil || poolStatus.AvailableReplicas != 1 {
		t.Fatalf("expected warm pool standby to remain unclaimed (available=1), got %+v err=%v", poolStatus, err)
	}

	// Delete box-1 with deleteVolumes=false -> rootfs PVC MUST be deleted, workspace PVC MUST stay.
	if err := r.DeleteBox(ctx, "cpod-vol-1", false); err != nil {
		t.Fatalf("DeleteBox(false) box-1 failed: %v", err)
	}
	if _, ok := memKube.GetPVC("cubepod-workloads", "cpod-vol-1-rootfs-pvc"); ok {
		t.Fatal("expected ephemeral cpod-vol-1-rootfs-pvc to be deleted on DeleteBox(..., false) for volumeKey box")
	}
	if _, ok := memKube.GetPVC("cubepod-workloads", wantWSPVC); !ok {
		t.Fatalf("expected deterministic workspace PVC %q to be retained on DeleteBox(..., false)", wantWSPVC)
	}

	// Reconcile box-2 with same VolumeKey -> reattaches the same deterministic workspace PVC.
	spec2 := spec1
	spec2.WarmPoolRef = ""
	st2, err := r.Reconcile(ctx, "cpod-vol-2", spec2)
	if err != nil {
		t.Fatalf("Reconcile box-2 failed: %v", err)
	}
	if st2.WorkspacePVCName != wantWSPVC {
		t.Fatalf("st2.WorkspacePVCName = %q; want %q", st2.WorkspacePVCName, wantWSPVC)
	}
	pod2, ok := memKube.GetPod("cubepod-workloads", st2.PodName)
	if !ok {
		t.Fatalf("expected pod %q for box-2", st2.PodName)
	}
	attachedWS := false
	for _, v := range pod2.Volumes {
		if v.Name == "workspace-volume" && v.PersistentVolumeClaim == wantWSPVC {
			attachedWS = true
		}
	}
	if !attachedWS {
		t.Fatalf("expected box-2 pod to mount retained PVC %q, got %+v", wantWSPVC, pod2.Volumes)
	}

	// Delete box-2 with deleteVolumes=true -> BOTH PVCs deleted.
	if err := r.DeleteBox(ctx, "cpod-vol-2", true); err != nil {
		t.Fatalf("DeleteBox(true) box-2 failed: %v", err)
	}
	if _, ok := memKube.GetPVC("cubepod-workloads", "cpod-vol-2-rootfs-pvc"); ok {
		t.Fatal("expected cpod-vol-2-rootfs-pvc deleted on DeleteBox(..., true)")
	}
	if _, ok := memKube.GetPVC("cubepod-workloads", wantWSPVC); ok {
		t.Fatalf("expected workspace PVC %q deleted on DeleteBox(..., true)", wantWSPVC)
	}
}

type failingEnsurePodKubeClient struct {
	*controller.MemoryKubeClient
	mu               sync.Mutex
	cancelOnEnsure   context.CancelFunc
	onEnsurePod      func(pod controller.PodManifest)
	createdPVCs      []string
	deletedPVCs      []string
	createdPods      []string
	deletedPods      []string
	deleteCtxExpired bool
}

func (f *failingEnsurePodKubeClient) EnsurePVC(ctx context.Context, pvc controller.BlockPVCManifest) error {
	f.mu.Lock()
	f.createdPVCs = append(f.createdPVCs, pvc.Name)
	f.mu.Unlock()
	return f.MemoryKubeClient.EnsurePVC(ctx, pvc)
}

func (f *failingEnsurePodKubeClient) DeletePVC(ctx context.Context, ns, name string) error {
	f.mu.Lock()
	if ctx.Err() != nil {
		f.deleteCtxExpired = true
	}
	f.deletedPVCs = append(f.deletedPVCs, name)
	f.mu.Unlock()
	return f.MemoryKubeClient.DeletePVC(ctx, ns, name)
}

func (f *failingEnsurePodKubeClient) DeletePod(ctx context.Context, ns, name string) error {
	f.mu.Lock()
	if ctx.Err() != nil {
		f.deleteCtxExpired = true
	}
	f.deletedPods = append(f.deletedPods, name)
	f.mu.Unlock()
	return f.MemoryKubeClient.DeletePod(ctx, ns, name)
}

func (f *failingEnsurePodKubeClient) EnsurePod(_ context.Context, pod controller.PodManifest) (string, error) {
	_, _ = f.MemoryKubeClient.EnsurePod(context.Background(), pod)
	f.mu.Lock()
	f.createdPods = append(f.createdPods, pod.Name)
	f.mu.Unlock()
	if f.onEnsurePod != nil {
		f.onEnsurePod(pod)
	}
	if f.cancelOnEnsure != nil {
		f.cancelOnEnsure()
	}
	return "", fmt.Errorf("injected EnsurePod timeout")
}

func TestReconciler_ColdCreateEnsurePodFailureRollback_PreservesVolumeKey(t *testing.T) {
	t.Run("ephemeral deletes both PVCs with un-canceled cleanup context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		memKube := controller.NewMemoryKubeClient()
		fk := &failingEnsurePodKubeClient{
			MemoryKubeClient: memKube,
			cancelOnEnsure:   cancel,
		}
		r := controller.NewReconciler(
			controller.WithKubeClient(fk),
			controller.WithNamespace("cubepod-workloads"),
		)

		_, err := r.Reconcile(ctx, "fail-ephemeral", v1alpha1.PodBoxSpec{
			DesiredState:     v1alpha1.DesiredStateRunning,
			RootfsGeneration: 1,
		})
		if err == nil {
			t.Fatal("expected Reconcile error when EnsurePod fails")
		}
		if fk.deleteCtxExpired {
			t.Fatal("expected rollback DeletePVC to use context.WithoutCancel, got canceled ctx")
		}
		if _, ok := memKube.GetPVC("cubepod-workloads", "fail-ephemeral-rootfs-pvc"); ok {
			t.Fatal("expected fail-ephemeral-rootfs-pvc cleaned up on cold-create failure")
		}
		if _, ok := memKube.GetPVC("cubepod-workloads", "fail-ephemeral-workspace-pvc"); ok {
			t.Fatal("expected ephemeral fail-ephemeral-workspace-pvc cleaned up on cold-create failure")
		}
		if box, _ := memKube.GetPodBox(context.Background(), "cubepod-workloads", "fail-ephemeral"); box != nil {
			t.Fatal("expected PodBox deleted on cold-create failure")
		}
	})

	t.Run("persistent VolumeKey retains workspace PVC on failure", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		memKube := controller.NewMemoryKubeClient()
		fk := &failingEnsurePodKubeClient{
			MemoryKubeClient: memKube,
			cancelOnEnsure:   cancel,
		}
		r := controller.NewReconciler(
			controller.WithKubeClient(fk),
			controller.WithNamespace("cubepod-workloads"),
		)

		spec := v1alpha1.PodBoxSpec{
			DesiredState:     v1alpha1.DesiredStateRunning,
			RootfsGeneration: 1,
			VolumeKey:        "tenant-user-persist",
		}
		_, err := r.Reconcile(ctx, "fail-persist", spec)
		if err == nil {
			t.Fatal("expected Reconcile error when EnsurePod fails")
		}
		if fk.deleteCtxExpired {
			t.Fatal("expected rollback DeletePVC to use context.WithoutCancel, got canceled ctx")
		}
		if _, ok := memKube.GetPVC("cubepod-workloads", "fail-persist-rootfs-pvc"); ok {
			t.Fatal("expected fail-persist-rootfs-pvc cleaned up on cold-create failure")
		}
		wantWS := controller.WorkspacePVCName("fail-persist", spec)
		if _, ok := memKube.GetPVC("cubepod-workloads", wantWS); !ok {
			t.Fatalf("expected deterministic workspace PVC %q to survive cold-create failure", wantWS)
		}
	})
}

func TestReconciler_WarmPoolEnsurePodFailureCleansPVCs(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	memKube := controller.NewMemoryKubeClient()
	fk := &failingEnsurePodKubeClient{
		MemoryKubeClient: memKube,
		cancelOnEnsure:   cancel,
	}
	r := controller.NewReconciler(
		controller.WithKubeClient(fk),
		controller.WithNamespace("cubepod-workloads"),
	)
	r.RegisterTemplate("base-tpl", sampleTemplate())

	_, err := r.ReconcileWarmPool(ctx, "warm-fail", v1alpha1.PodWarmPoolSpec{
		TemplateRef: "base-tpl",
		Replicas:    1,
	})
	if err != nil {
		t.Fatalf("ReconcileWarmPool returned unexpected error: %v", err)
	}
	if fk.deleteCtxExpired {
		t.Fatal("expected rollback DeletePod/DeletePVC to use context.WithoutCancel, got canceled ctx")
	}
	if len(fk.createdPods) == 0 || len(fk.deletedPods) != len(fk.createdPods) {
		t.Fatalf("expected all %d warm pods cleaned up after EnsurePod failure, got created=%v deleted=%v", len(fk.createdPods), fk.createdPods, fk.deletedPods)
	}
	pods, err := memKube.ListPods(context.Background(), "cubepod-workloads", "")
	if err != nil {
		t.Fatalf("ListPods failed: %v", err)
	}
	if len(pods) != 0 {
		t.Fatalf("expected 0 remaining pods after EnsurePod failure cleanup, got %+v", pods)
	}
	if len(fk.createdPVCs) == 0 {
		t.Fatal("expected warm pool PVCs created before EnsurePod failure")
	}
	if len(fk.deletedPVCs) != len(fk.createdPVCs) {
		t.Fatalf("expected all %d warm PVCs cleaned up after EnsurePod failure, got created=%v deleted=%v", len(fk.createdPVCs), fk.createdPVCs, fk.deletedPVCs)
	}
	for _, pvcName := range fk.createdPVCs {
		if _, ok := memKube.GetPVC("cubepod-workloads", pvcName); ok {
			t.Fatalf("warm PVC %q leaked after EnsurePod failure", pvcName)
		}
	}
}

func TestReconciler_WarmPoolEnsurePodFailureStopsWhenPoolDeleted(t *testing.T) {
	ctx := context.Background()
	memKube := controller.NewMemoryKubeClient()
	poolSpec := v1alpha1.PodWarmPoolSpec{
		TemplateRef: "base-tpl",
		Replicas:    2,
	}
	if err := memKube.UpsertPodWarmPool(ctx, v1alpha1.PodWarmPool{
		APIVersion: "cubepod.io/v1alpha1",
		Kind:       "PodWarmPool",
		Metadata: v1alpha1.ObjectMeta{
			Name:      "warm-del-pool",
			Namespace: "cubepod-workloads",
		},
		Spec: poolSpec,
	}); err != nil {
		t.Fatalf("UpsertPodWarmPool failed: %v", err)
	}

	fk := &failingEnsurePodKubeClient{
		MemoryKubeClient: memKube,
		onEnsurePod: func(_ controller.PodManifest) {
			_ = memKube.DeletePodWarmPool(context.Background(), "cubepod-workloads", "warm-del-pool")
		},
	}
	r := controller.NewReconciler(
		controller.WithKubeClient(fk),
		controller.WithNamespace("cubepod-workloads"),
	)
	r.RegisterTemplate("base-tpl", sampleTemplate())
	if _, err := r.SyncFromKube(ctx); err != nil {
		t.Fatalf("SyncFromKube failed: %v", err)
	}

	if _, err := r.ReconcileWarmPool(ctx, "warm-del-pool", poolSpec); err != nil {
		t.Fatalf("ReconcileWarmPool returned unexpected error: %v", err)
	}
	if len(fk.createdPods) == 0 || len(fk.createdPods) > int(poolSpec.Replicas) {
		t.Fatalf("expected ReconcileWarmPool to stop after pool deletion without retrying (<=%d EnsurePod attempts), got %d (%v)", poolSpec.Replicas, len(fk.createdPods), fk.createdPods)
	}
	if len(fk.deletedPods) != len(fk.createdPods) || len(fk.deletedPVCs) != len(fk.createdPVCs) {
		t.Fatalf("expected failed attempt pod+PVCs deleted, got createdPods=%v deletedPods=%v createdPVCs=%v deletedPVCs=%v", fk.createdPods, fk.deletedPods, fk.createdPVCs, fk.deletedPVCs)
	}
}

func TestReconciler_WithEgressUpstreamCA(t *testing.T) {
	ctx := context.Background()
	memKube := controller.NewMemoryKubeClient()
	upstreamCA := []byte("-----BEGIN CERTIFICATE-----\nFAKE-UPSTREAM-CA\n-----END CERTIFICATE-----\n")

	r := controller.NewReconciler(
		controller.WithKubeClient(memKube),
		controller.WithNamespace("cubepod-workloads"),
		controller.WithEgressUpstreamCA(upstreamCA),
	)
	tpl := sampleTemplate()
	tpl.Egress = v1alpha1.EgressConfig{
		Enabled:     true,
		Image:       "egress:v1",
		ExchangeURL: "https://192.168.1.215:9443/api/v1/internal/egress/exchange",
	}
	r.RegisterTemplate("egress-upstream-ca-tpl", tpl)

	if _, err := r.Reconcile(ctx, "upstream-ca-box", v1alpha1.PodBoxSpec{
		TemplateRef:      "egress-upstream-ca-tpl",
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
	}); err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}

	sec, err := memKube.GetSecret(ctx, "cubepod-workloads", "upstream-ca-box-egress-mtls")
	if err != nil {
		t.Fatalf("GetSecret failed: %v", err)
	}
	if string(sec.Data["upstream-ca.crt"]) != string(upstreamCA) {
		t.Fatalf("upstream-ca.crt = %q; want %q", string(sec.Data["upstream-ca.crt"]), string(upstreamCA))
	}
}

type failOnSecondEnsurePodKubeClient struct {
	*controller.MemoryKubeClient
	ensureCalls int
}

func (f *failOnSecondEnsurePodKubeClient) EnsurePod(ctx context.Context, pod controller.PodManifest) (string, error) {
	f.ensureCalls++
	if f.ensureCalls >= 2 {
		return "", fmt.Errorf("injected EnsurePod timeout")
	}
	return f.MemoryKubeClient.EnsurePod(ctx, pod)
}

func TestReconciler_ResetRootFS_EnsurePodFailure_PersistsNewGenInPodBox(t *testing.T) {
	ctx := context.Background()
	memKube := controller.NewMemoryKubeClient()
	fk := &failOnSecondEnsurePodKubeClient{MemoryKubeClient: memKube}
	r := controller.NewReconciler(
		controller.WithKubeClient(fk),
		controller.WithNamespace("cubepod-workloads"),
	)
	r.RegisterTemplate("base-tpl", sampleTemplate())

	spec1 := v1alpha1.PodBoxSpec{
		TemplateRef:      "base-tpl",
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
		VolumeKey:        "ws-key-1",
	}
	if _, err := r.Reconcile(ctx, "reset-persist-box", spec1); err != nil {
		t.Fatalf("initial Reconcile failed: %v", err)
	}

	spec2 := spec1
	spec2.RootfsGeneration = 2
	if _, err := r.Reconcile(ctx, "reset-persist-box", spec2); err == nil {
		t.Fatal("expected Reconcile error on injected EnsurePod failure")
	}

	box, err := memKube.GetPodBox(ctx, "cubepod-workloads", "reset-persist-box")
	if err != nil {
		t.Fatalf("GetPodBox failed: %v", err)
	}
	if box.Spec.RootfsGeneration != 2 || box.Status.ObservedRootfsGen != 2 {
		t.Fatalf("expected generation=2 persisted in PodBox, got spec=%d status=%d", box.Spec.RootfsGeneration, box.Status.ObservedRootfsGen)
	}
	wantPVC := "reset-persist-box-rootfs-gen2-pvc"
	if box.Status.RootfsPVCName != wantPVC {
		t.Fatalf("RootfsPVCName = %q; want %q", box.Status.RootfsPVCName, wantPVC)
	}
	if box.Status.Phase != v1alpha1.PodBoxPhaseProvisioning {
		t.Fatalf("Phase = %q; want %q", box.Status.Phase, v1alpha1.PodBoxPhaseProvisioning)
	}
}

type failOnToggleSecretKubeClient struct {
	*controller.MemoryKubeClient
	failCreateSecret bool
}

func (f *failOnToggleSecretKubeClient) CreateSecret(ctx context.Context, secret controller.KubeSecret) error {
	if f.failCreateSecret {
		return fmt.Errorf("injected CreateSecret error")
	}
	return f.MemoryKubeClient.CreateSecret(ctx, secret)
}

func TestReconciler_ForkFrom_RollbackOnEnsurePodFailure(t *testing.T) {
	ctx := context.Background()
	memKube := controller.NewMemoryKubeClient()
	fk := &failOnSecondEnsurePodKubeClient{MemoryKubeClient: memKube}
	r := controller.NewReconciler(
		controller.WithKubeClient(fk),
		controller.WithNamespace("cubepod-workloads"),
	)
	r.RegisterTemplate("base-tpl", sampleTemplate())

	if _, err := r.Reconcile(ctx, "fork-parent", v1alpha1.PodBoxSpec{
		TemplateRef:      "base-tpl",
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
	}); err != nil {
		t.Fatalf("parent Reconcile failed: %v", err)
	}

	if _, err := r.Reconcile(ctx, "fork-child", v1alpha1.PodBoxSpec{
		TemplateRef:      "base-tpl",
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
		ForkFrom:         &v1alpha1.ForkSource{PodBoxName: "fork-parent"},
	}); err == nil {
		t.Fatal("expected child ForkFrom Reconcile to fail on EnsurePod error")
	}

	if _, ok := memKube.GetPVC("cubepod-workloads", "fork-child-rootfs-pvc"); ok {
		t.Fatal("expected fork-child-rootfs-pvc rolled back after EnsurePod failure")
	}
	if _, ok := memKube.GetPVC("cubepod-workloads", "fork-child-workspace-pvc"); ok {
		t.Fatal("expected fork-child-workspace-pvc rolled back after EnsurePod failure")
	}
	if box, _ := memKube.GetPodBox(ctx, "cubepod-workloads", "fork-child"); box != nil {
		t.Fatal("expected fork-child PodBox deleted after EnsurePod failure")
	}
}

func TestReconciler_ResetRootFS_EnsureEgressSecretsFailure_PersistsNewGen(t *testing.T) {
	ctx := context.Background()
	memKube := controller.NewMemoryKubeClient()
	sk := &failOnToggleSecretKubeClient{MemoryKubeClient: memKube}
	r := controller.NewReconciler(
		controller.WithKubeClient(sk),
		controller.WithNamespace("cubepod-workloads"),
	)
	tpl := sampleTemplate()
	tpl.Egress.Enabled = true
	r.RegisterTemplate("egress-reset-tpl", tpl)

	spec1 := v1alpha1.PodBoxSpec{
		TemplateRef:      "egress-reset-tpl",
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
		VolumeKey:        "ws-egress-key-1",
		NetworkPolicy: &v1alpha1.NetworkPolicySpec{
			DefaultAction: v1alpha1.NetworkDefaultDeny,
			AllowHosts:    []string{"api.github.com"},
		},
	}
	if _, err := r.Reconcile(ctx, "reset-egress-box", spec1); err != nil {
		t.Fatalf("initial Reconcile failed: %v", err)
	}

	sk.failCreateSecret = true
	spec2 := spec1
	spec2.RootfsGeneration = 2
	spec2.NetworkPolicy = &v1alpha1.NetworkPolicySpec{
		DefaultAction: v1alpha1.NetworkDefaultDeny,
		AllowHosts:    []string{"api.github.com", "pypi.org"},
	}
	if _, err := r.Reconcile(ctx, "reset-egress-box", spec2); err == nil {
		t.Fatal("expected Reconcile error on injected CreateSecret failure")
	}

	box, err := memKube.GetPodBox(ctx, "cubepod-workloads", "reset-egress-box")
	if err != nil {
		t.Fatalf("GetPodBox failed: %v", err)
	}
	if box.Spec.RootfsGeneration != 2 || box.Status.ObservedRootfsGen != 2 {
		t.Fatalf("expected generation=2 persisted in PodBox, got spec=%d status=%d", box.Spec.RootfsGeneration, box.Status.ObservedRootfsGen)
	}
	wantPVC := "reset-egress-box-rootfs-gen2-pvc"
	if box.Status.RootfsPVCName != wantPVC {
		t.Fatalf("RootfsPVCName = %q; want %q", box.Status.RootfsPVCName, wantPVC)
	}
	if box.Status.Phase != v1alpha1.PodBoxPhaseProvisioning {
		t.Fatalf("Phase = %q; want %q", box.Status.Phase, v1alpha1.PodBoxPhaseProvisioning)
	}
}

func TestReconciler_SyncFromKube_WarmPoolDeletion_UnsanitizedPoolName(t *testing.T) {
	ctx := context.Background()
	memKube := controller.NewMemoryKubeClient()
	r := controller.NewReconciler(
		controller.WithKubeClient(memKube),
		controller.WithNamespace("cubepod-workloads"),
	)

	const poolName = "Delete_Pool_Upper"
	if _, err := r.ReconcileWarmPool(ctx, poolName, v1alpha1.PodWarmPoolSpec{
		TemplateRef: "base-tpl",
		Replicas:    1,
	}); err != nil {
		t.Fatalf("ReconcileWarmPool failed: %v", err)
	}

	podsBefore, err := memKube.ListPods(ctx, "cubepod-workloads", "")
	if err != nil || len(podsBefore) != 1 {
		t.Fatalf("expected 1 standby warm pod before deletion, got %d (err=%v)", len(podsBefore), err)
	}

	if err := memKube.DeletePodWarmPool(ctx, "cubepod-workloads", poolName); err != nil {
		t.Fatalf("DeletePodWarmPool failed: %v", err)
	}
	r.SetPoolCreatedAt(poolName, time.Now().Add(-15*time.Second))

	if _, err := r.SyncFromKube(ctx); err != nil {
		t.Fatalf("SyncFromKube failed: %v", err)
	}

	podsAfter, err := memKube.ListPods(ctx, "cubepod-workloads", "")
	if err != nil {
		t.Fatalf("ListPods after sync failed: %v", err)
	}
	if len(podsAfter) != 0 {
		t.Fatalf("expected standby warm pod cleaned up after deletion, still found %d", len(podsAfter))
	}
}

func TestWithDefaultEgressImage(t *testing.T) {
	ctx := context.Background()
	memKube := controller.NewMemoryKubeClient()
	r := controller.NewReconciler(
		controller.WithKubeClient(memKube),
		controller.WithNamespace("cubepod-workloads"),
		controller.WithDefaultEgressImage("hub.example.com/cubepod-egress:v0.5.1"),
	)

	tplDefault := sampleTemplate()
	tplDefault.Egress.Enabled = true
	tplDefault.Egress.Image = ""
	r.RegisterTemplate("egress-default-img", tplDefault)

	if _, err := r.Reconcile(ctx, "egress-default-box", v1alpha1.PodBoxSpec{
		TemplateRef:      "egress-default-img",
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
	}); err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}
	pod, ok := memKube.GetPod("cubepod-workloads", "egress-default-box")
	if !ok {
		t.Fatal("expected pod in MemoryKubeClient")
	}
	var gotImg string
	for _, c := range pod.Containers {
		if c.Name == "egress" {
			gotImg = c.Image
		}
	}
	if gotImg != "hub.example.com/cubepod-egress:v0.5.1" {
		t.Fatalf("egress container image = %q; want hub.example.com/cubepod-egress:v0.5.1", gotImg)
	}

	// Explicit template egress.image should not be overwritten by defaultEgressImage.
	tplExplicit := sampleTemplate()
	tplExplicit.Egress.Enabled = true
	tplExplicit.Egress.Image = "custom/egress:v9"
	r.RegisterTemplate("egress-explicit-img", tplExplicit)

	if _, err := r.Reconcile(ctx, "egress-explicit-box", v1alpha1.PodBoxSpec{
		TemplateRef:      "egress-explicit-img",
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
	}); err != nil {
		t.Fatalf("Reconcile explicit failed: %v", err)
	}
	podExp, ok := memKube.GetPod("cubepod-workloads", "egress-explicit-box")
	if !ok {
		t.Fatal("expected explicit pod in MemoryKubeClient")
	}
	gotImg = ""
	for _, c := range podExp.Containers {
		if c.Name == "egress" {
			gotImg = c.Image
		}
	}
	if gotImg != "custom/egress:v9" {
		t.Fatalf("explicit egress container image = %q; want custom/egress:v9", gotImg)
	}
}

type ensureCountingKubeClient struct {
	*controller.MemoryKubeClient
	ensurePodCalls int
}

func (c *ensureCountingKubeClient) EnsurePod(ctx context.Context, pod controller.PodManifest) (string, error) {
	c.ensurePodCalls++
	return c.MemoryKubeClient.EnsurePod(ctx, pod)
}

func TestWarmPoolClaim_SkipsRedundantEnsurePodAndSetsReadinessProbe(t *testing.T) {
	ctx := context.Background()
	memKube := controller.NewMemoryKubeClient()
	ck := &ensureCountingKubeClient{MemoryKubeClient: memKube}
	r := controller.NewReconciler(
		controller.WithKubeClient(ck),
		controller.WithNamespace("cubepod-workloads"),
	)

	tpl := sampleTemplate()
	r.RegisterTemplate("fast-claim-tpl", tpl)

	// BuildKataPod must attach a podd /health:49983 readinessProbe.
	pod := controller.BuildKataPod("probe-check", tpl, v1alpha1.PodBoxSpec{RootfsGeneration: 1}, v1alpha1.PodBoxStatus{PodName: "probe-check"})
	if len(pod.Containers) == 0 || pod.Containers[0].ReadinessProbe == nil || pod.Containers[0].ReadinessProbe.HTTPGet == nil {
		t.Fatalf("expected ReadinessProbe on main container, got %+v", pod.Containers)
	}
	if pod.Containers[0].ReadinessProbe.HTTPGet.Path != "/health" || pod.Containers[0].ReadinessProbe.HTTPGet.Port != 49983 {
		t.Fatalf("unexpected readinessProbe target: %+v", pod.Containers[0].ReadinessProbe.HTTPGet)
	}

	if _, err := r.ReconcileWarmPool(ctx, "fast-claim-pool", v1alpha1.PodWarmPoolSpec{
		TemplateRef: "fast-claim-tpl",
		Replicas:    1,
	}); err != nil {
		t.Fatalf("ReconcileWarmPool failed: %v", err)
	}
	if ck.ensurePodCalls != 1 {
		t.Fatalf("expected 1 EnsurePod call during warmup, got %d", ck.ensurePodCalls)
	}

	st, err := r.Reconcile(ctx, "fast-claim-box", v1alpha1.PodBoxSpec{
		TemplateRef:      "fast-claim-tpl",
		WarmPoolRef:      "fast-claim-pool",
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
	})
	if err != nil {
		t.Fatalf("Reconcile claim failed: %v", err)
	}
	if st.Reason != "WarmPoolClaimed" {
		t.Fatalf("Reason = %q; want WarmPoolClaimed", st.Reason)
	}
	if st.PodIP == "" {
		t.Fatal("expected PodIP preserved on claimed box status")
	}
	if ck.ensurePodCalls != 1 {
		t.Fatalf("expected WarmPool claim to skip redundant EnsurePod (calls=%d; want 1)", ck.ensurePodCalls)
	}
}

type snapshotRecordingKubeClient struct {
	*controller.MemoryKubeClient
	mu            sync.Mutex
	createdSnaps  []controller.VolumeSnapshot
	waitedSnaps   []string
	deletedSnaps  []string
	failWaitName  string
	failEnsurePod bool
}

func (s *snapshotRecordingKubeClient) EnsureVolumeSnapshot(ctx context.Context, snap controller.VolumeSnapshot) error {
	s.mu.Lock()
	s.createdSnaps = append(s.createdSnaps, snap)
	s.mu.Unlock()
	return s.MemoryKubeClient.EnsureVolumeSnapshot(ctx, snap)
}

func (s *snapshotRecordingKubeClient) WaitVolumeSnapshotReady(ctx context.Context, ns, name string) error {
	s.mu.Lock()
	s.waitedSnaps = append(s.waitedSnaps, name)
	s.mu.Unlock()
	if s.failWaitName != "" && name == s.failWaitName {
		return fmt.Errorf("injected snapshot wait error for %s", name)
	}
	return s.MemoryKubeClient.WaitVolumeSnapshotReady(ctx, ns, name)
}

func (s *snapshotRecordingKubeClient) DeleteVolumeSnapshot(ctx context.Context, ns, name string) error {
	s.mu.Lock()
	s.deletedSnaps = append(s.deletedSnaps, name)
	s.mu.Unlock()
	return s.MemoryKubeClient.DeleteVolumeSnapshot(ctx, ns, name)
}

func (s *snapshotRecordingKubeClient) EnsurePod(ctx context.Context, pod controller.PodManifest) (string, error) {
	if s.failEnsurePod {
		return "", fmt.Errorf("injected EnsurePod failure")
	}
	return s.MemoryKubeClient.EnsurePod(ctx, pod)
}

func TestReconcile_ForkFrom_SnapshotMode_LifecycleAndCleanup(t *testing.T) {
	ctx := context.Background()
	mk := controller.NewMemoryKubeClient()
	recKC := &snapshotRecordingKubeClient{MemoryKubeClient: mk}

	r := controller.NewReconciler(
		controller.WithKubeClient(recKC),
		controller.WithForkMode("snapshot", "longhorn-v2-snapclass"),
	)

	parentSpec := v1alpha1.PodBoxSpec{
		TemplateRef:      "ubuntu:24.04",
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
	}
	if _, err := r.Reconcile(ctx, "parent-snap", parentSpec); err != nil {
		t.Fatalf("parent v1 reconcile failed: %v", err)
	}
	parentSpec.RootfsGeneration = 2
	if _, err := r.Reconcile(ctx, "parent-snap", parentSpec); err != nil {
		t.Fatalf("parent v2 reconcile failed: %v", err)
	}

	childSpec := v1alpha1.PodBoxSpec{
		TemplateRef:      "ubuntu:24.04",
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
		ForkFrom:         &v1alpha1.ForkSource{PodBoxName: "parent-snap"},
	}
	if _, err := r.Reconcile(ctx, "child-snap", childSpec); err != nil {
		t.Fatalf("child snapshot fork failed: %v", err)
	}

	if len(recKC.createdSnaps) != 2 {
		t.Fatalf("expected 2 VolumeSnapshots created, got %d", len(recKC.createdSnaps))
	}
	snapSources := make(map[string]string, len(recKC.createdSnaps))
	for _, sn := range recKC.createdSnaps {
		snapSources[sn.Metadata.Name] = sn.Spec.Source.PersistentVolumeClaimName
	}
	if snapSources["child-snap-rootfs-snap"] != "parent-snap-rootfs-gen2-pvc" {
		t.Fatalf("expected rootfs snapshot source parent-snap-rootfs-gen2-pvc, got %q", snapSources["child-snap-rootfs-snap"])
	}
	if snapSources["child-snap-workspace-snap"] != "parent-snap-workspace-pvc" {
		t.Fatalf("expected workspace snapshot source parent-snap-workspace-pvc, got %q", snapSources["child-snap-workspace-snap"])
	}
	for _, sn := range recKC.createdSnaps {
		if sn.Spec.VolumeSnapshotClassName == nil || *sn.Spec.VolumeSnapshotClassName != "longhorn-v2-snapclass" {
			t.Fatalf("expected volumeSnapshotClassName longhorn-v2-snapclass, got %v", sn.Spec.VolumeSnapshotClassName)
		}
	}
	if len(recKC.waitedSnaps) != 2 {
		t.Fatalf("expected 2 WaitVolumeSnapshotReady calls, got %v", recKC.waitedSnaps)
	}

	childRootPVC, ok := mk.GetPVC("cubepod-workloads", "child-snap-rootfs-pvc")
	if !ok {
		t.Fatal("expected child-snap-rootfs-pvc")
	}
	if childRootPVC.DataSourceSnapshot != "child-snap-rootfs-snap" ||
		childRootPVC.DataSourceKind != "VolumeSnapshot" ||
		childRootPVC.DataSourceAPIGroup != "snapshot.storage.k8s.io" ||
		childRootPVC.DataSourcePVC != "" {
		t.Fatalf("unexpected child rootfs PVC dataSource: %+v", childRootPVC)
	}

	childWsPVC, ok := mk.GetPVC("cubepod-workloads", "child-snap-workspace-pvc")
	if !ok {
		t.Fatal("expected child-snap-workspace-pvc")
	}
	if childWsPVC.DataSourceSnapshot != "child-snap-workspace-snap" ||
		childWsPVC.DataSourceKind != "VolumeSnapshot" ||
		childWsPVC.DataSourceAPIGroup != "snapshot.storage.k8s.io" {
		t.Fatalf("unexpected child workspace PVC dataSource: %+v", childWsPVC)
	}

	// Temporary snapshots must be cleaned up upon completion
	if len(recKC.deletedSnaps) != 2 {
		t.Fatalf("expected 2 DeleteVolumeSnapshot cleanup calls, got %v", recKC.deletedSnaps)
	}
	if len(mk.VolumeSnapshots) != 0 {
		t.Fatalf("expected 0 remaining VolumeSnapshots in memory, got %d", len(mk.VolumeSnapshots))
	}

	fm := r.ForkMetrics()
	if fm.ForksTotal["snapshot"]["ok"] != 1 || fm.ForkDurationCount != 1 {
		t.Fatalf("unexpected ForkMetrics after snapshot fork: %+v", fm)
	}
}

func TestReconcile_ForkFrom_SnapshotMode_RollbackOnFailure(t *testing.T) {
	ctx := context.Background()
	mk := controller.NewMemoryKubeClient()
	recKC := &snapshotRecordingKubeClient{MemoryKubeClient: mk}

	r := controller.NewReconciler(
		controller.WithKubeClient(recKC),
		controller.WithForkMode("snapshot", "snap-class"),
	)

	if _, err := r.Reconcile(ctx, "snap-parent", v1alpha1.PodBoxSpec{
		TemplateRef:      "ubuntu:24.04",
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
	}); err != nil {
		t.Fatalf("parent reconcile failed: %v", err)
	}

	// 1. WaitVolumeSnapshotReady fails -> cleans up snapshots and records error metric
	recKC.failWaitName = "fail-wait-child-workspace-snap"
	if _, err := r.Reconcile(ctx, "fail-wait-child", v1alpha1.PodBoxSpec{
		TemplateRef:      "ubuntu:24.04",
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
		ForkFrom:         &v1alpha1.ForkSource{PodBoxName: "snap-parent"},
	}); err == nil {
		t.Fatal("expected snapshot fork to fail on WaitVolumeSnapshotReady error")
	}
	if len(mk.VolumeSnapshots) != 0 {
		t.Fatalf("expected temporary snapshots deleted on wait failure, got %d", len(mk.VolumeSnapshots))
	}

	// 2. EnsurePod fails after PVC creation -> rollback cleans PVCs and snapshots
	recKC.failWaitName = ""
	recKC.failEnsurePod = true
	if _, err := r.Reconcile(ctx, "fail-pod-child", v1alpha1.PodBoxSpec{
		TemplateRef:      "ubuntu:24.04",
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
		ForkFrom:         &v1alpha1.ForkSource{PodBoxName: "snap-parent"},
	}); err == nil {
		t.Fatal("expected snapshot fork to fail on EnsurePod error")
	}
	if len(mk.VolumeSnapshots) != 0 {
		t.Fatalf("expected temporary snapshots deleted on EnsurePod rollback, got %d", len(mk.VolumeSnapshots))
	}
	if _, ok := mk.GetPVC("cubepod-workloads", "fail-pod-child-rootfs-pvc"); ok {
		t.Fatal("expected child rootfs PVC rolled back on EnsurePod error")
	}

	fm := r.ForkMetrics()
	if fm.ForksTotal["snapshot"]["error"] != 2 || fm.ForkDurationCount != 2 {
		t.Fatalf("expected 2 snapshot fork errors recorded, got %+v", fm)
	}
}

func TestReconciler_TransparentEgressAndDefaultEgressOptions(t *testing.T) {
	ctx := context.Background()

	// 1. DefaultEgressEnabled=true + TransparentEgress=false
	mkOff := controller.NewMemoryKubeClient()
	rOff := controller.NewReconciler(
		controller.WithKubeClient(mkOff),
		controller.WithEgressDefaults(true, "ghcr.io/cubeplexai/cubepod-egress:v0.6.0", "https://exchange.cubeplex.svc:8443"),
		controller.WithTransparentEgress(false),
	)
	if !rOff.DefaultEgressEnabled() || rOff.TransparentEgressEnabled() {
		t.Fatalf("unexpected flags: defaultEgress=%v transparent=%v", rOff.DefaultEgressEnabled(), rOff.TransparentEgressEnabled())
	}

	if _, err := rOff.Reconcile(ctx, "egress-default-off-trans", v1alpha1.PodBoxSpec{
		TemplateRef:      "ubuntu:24.04",
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
	}); err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}

	podOff, ok := mkOff.GetPod("cubepod-workloads", "egress-default-off-trans")
	if !ok {
		t.Fatal("expected pod in MemoryKubeClient")
	}
	if len(podOff.Containers) != 2 || podOff.Containers[1].Name != "egress" {
		t.Fatalf("expected egress sidecar injected via DefaultEgressEnabled, got %+v", podOff.Containers)
	}
	egressOff := podOff.Containers[1]
	if egressOff.Image != "ghcr.io/cubeplexai/cubepod-egress:v0.6.0" {
		t.Fatalf("unexpected egress image: %q", egressOff.Image)
	}
	if v, exists := envValue(egressOff.Env, "EXCHANGE_URL"); !exists || v != "https://exchange.cubeplex.svc:8443" {
		t.Fatalf("unexpected EXCHANGE_URL: %q (%v)", v, exists)
	}
	if _, exists := envValue(egressOff.Env, "CUBEPOD_TRANSPARENT"); exists {
		t.Fatal("did not expect CUBEPOD_TRANSPARENT when WithTransparentEgress(false)")
	}
	if egressOff.SecurityContext != nil {
		t.Fatalf("expected nil egress SecurityContext when WithTransparentEgress(false), got %+v", egressOff.SecurityContext)
	}

	// 2. DefaultEgressEnabled=true + TransparentEgress=true (default)
	mkOn := controller.NewMemoryKubeClient()
	rOn := controller.NewReconciler(
		controller.WithKubeClient(mkOn),
		controller.WithDefaultEgressEnabled(true),
		controller.WithDefaultEgressImage("ghcr.io/cubeplexai/cubepod-egress:v0.6.0"),
		controller.WithDefaultEgressExchangeURL("https://exchange.cubeplex.svc:8443"),
	)
	if !rOn.TransparentEgressEnabled() {
		t.Fatal("expected TransparentEgressEnabled to default to true")
	}
	if _, err := rOn.Reconcile(ctx, "egress-default-on-trans", v1alpha1.PodBoxSpec{
		TemplateRef:      "ubuntu:24.04",
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
	}); err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}
	podOn, ok := mkOn.GetPod("cubepod-workloads", "egress-default-on-trans")
	if !ok {
		t.Fatal("expected pod in MemoryKubeClient")
	}
	egressOn := podOn.Containers[1]
	if v, exists := envValue(egressOn.Env, "CUBEPOD_TRANSPARENT"); !exists || v != "1" {
		t.Fatalf("expected CUBEPOD_TRANSPARENT=1, got (%q, %v)", v, exists)
	}
	if egressOn.SecurityContext == nil || egressOn.SecurityContext.Capabilities == nil ||
		len(egressOn.SecurityContext.Capabilities.Add) != 1 || egressOn.SecurityContext.Capabilities.Add[0] != "NET_ADMIN" {
		t.Fatalf("expected NET_ADMIN capability on egress container, got %+v", egressOn.SecurityContext)
	}
}

func TestReconcileWarmPool_DefaultEgressSecretsCreatedAndCleaned(t *testing.T) {
	ctx := context.Background()
	mk := controller.NewMemoryKubeClient()
	r := controller.NewReconciler(
		controller.WithKubeClient(mk),
		controller.WithDefaultEgressEnabled(true),
	)

	wp, err := r.ReconcileWarmPool(ctx, "egress-wp", v1alpha1.PodWarmPoolSpec{
		TemplateRef: "ubuntu:24.04",
		Replicas:    2,
	})
	if err != nil {
		t.Fatalf("ReconcileWarmPool failed: %v", err)
	}
	if wp.AvailableReplicas != 2 {
		t.Fatalf("AvailableReplicas = %d; want 2", wp.AvailableReplicas)
	}
	for _, id := range []string{"egress-wp-warm-1", "egress-wp-warm-2"} {
		if _, err := mk.GetSecret(ctx, "cubepod-workloads", id+"-egress-mtls"); err != nil {
			t.Fatalf("expected standby egress mTLS secret for %s: %v", id, err)
		}
		if _, err := mk.GetSecret(ctx, "cubepod-workloads", id+"-egress-ca"); err != nil {
			t.Fatalf("expected standby egress CA secret for %s: %v", id, err)
		}
	}

	// Scale down removes standby egress secrets
	if _, err := r.ReconcileWarmPool(ctx, "egress-wp", v1alpha1.PodWarmPoolSpec{
		TemplateRef: "ubuntu:24.04",
		Replicas:    1,
	}); err != nil {
		t.Fatalf("scale-down ReconcileWarmPool failed: %v", err)
	}
	if _, err := mk.GetSecret(ctx, "cubepod-workloads", "egress-wp-warm-1-egress-mtls"); err == nil {
		t.Fatal("expected scaled-down warm pod egress-mtls secret to be deleted")
	}

	// Box with custom NetworkPolicy must cold-start with its own boxName secrets rather than claiming warm pod
	customSt, err := r.Reconcile(ctx, "custom-net-box", v1alpha1.PodBoxSpec{
		TemplateRef:      "ubuntu:24.04",
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
		WarmPoolRef:      "egress-wp",
		NetworkPolicy:    &v1alpha1.NetworkPolicySpec{DefaultAction: "deny"},
	})
	if err != nil {
		t.Fatalf("Reconcile custom-net-box failed: %v", err)
	}
	if customSt.PodName != "custom-net-box" {
		t.Fatalf("expected custom NetworkPolicy box to cold-start on custom-net-box, got %q", customSt.PodName)
	}
	if _, err := mk.GetSecret(ctx, "cubepod-workloads", "custom-net-box-egress-mtls"); err != nil {
		t.Fatalf("expected egress-mtls secret for custom-net-box: %v", err)
	}

	// Claim remaining warm pod and verify DeleteBox cleans up its standby egress secrets
	claimedSt, err := r.Reconcile(ctx, "claimed-box", v1alpha1.PodBoxSpec{
		TemplateRef:      "ubuntu:24.04",
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
		WarmPoolRef:      "egress-wp",
	})
	if err != nil {
		t.Fatalf("Reconcile claimed-box failed: %v", err)
	}
	if claimedSt.PodName != "egress-wp-warm-2" {
		t.Fatalf("expected claimed warm pod egress-wp-warm-2, got %q", claimedSt.PodName)
	}
	if err := r.DeleteBox(ctx, "claimed-box", true); err != nil {
		t.Fatalf("DeleteBox failed: %v", err)
	}
	if _, err := mk.GetSecret(ctx, "cubepod-workloads", "egress-wp-warm-2-egress-mtls"); err == nil {
		t.Fatal("expected DeleteBox to clean up claimed warm pod egress-mtls secret")
	}
}

func TestReconcile_ForkFrom_SnapshotMode_LongNameHashAndFilesystemRejection(t *testing.T) {
	ctx := context.Background()

	// 1. Snapshot fork mode rejects volumeMode=Filesystem cleanly
	mkFS := controller.NewMemoryKubeClient()
	rFS := controller.NewReconciler(
		controller.WithKubeClient(mkFS),
		controller.WithVolumeMode("Filesystem"),
		controller.WithForkMode("snapshot", "snap-class"),
	)
	if _, err := rFS.Reconcile(ctx, "fs-parent", v1alpha1.PodBoxSpec{
		TemplateRef:      "ubuntu:24.04",
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
	}); err != nil {
		t.Fatalf("fs-parent Reconcile failed: %v", err)
	}
	if _, err := rFS.Reconcile(ctx, "fs-child", v1alpha1.PodBoxSpec{
		TemplateRef:      "ubuntu:24.04",
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
		ForkFrom:         &v1alpha1.ForkSource{PodBoxName: "fs-parent"},
	}); err == nil {
		t.Fatal("expected snapshot fork mode to reject volumeMode=Filesystem")
	}

	// 2. Long sandbox names (>51 chars) sharing a 50-char prefix produce distinct VolumeSnapshot names
	mk := controller.NewMemoryKubeClient()
	recKC := &snapshotRecordingKubeClient{MemoryKubeClient: mk}
	r := controller.NewReconciler(
		controller.WithKubeClient(recKC),
		controller.WithForkMode("snapshot", "snap-class"),
	)
	if _, err := r.Reconcile(ctx, "parent-box", v1alpha1.PodBoxSpec{
		TemplateRef:      "ubuntu:24.04",
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
	}); err != nil {
		t.Fatalf("parent Reconcile failed: %v", err)
	}

	sharedPrefix := strings.Repeat("a", 50)
	childA := sharedPrefix + "-fork-alpha-123456"
	childB := sharedPrefix + "-fork-bravo-789012"
	for _, id := range []string{childA, childB} {
		if _, err := r.Reconcile(ctx, id, v1alpha1.PodBoxSpec{
			TemplateRef:      "ubuntu:24.04",
			DesiredState:     v1alpha1.DesiredStateRunning,
			RootfsGeneration: 1,
			ForkFrom:         &v1alpha1.ForkSource{PodBoxName: "parent-box"},
		}); err != nil {
			t.Fatalf("fork %s failed: %v", id, err)
		}
	}
	if len(recKC.createdSnaps) != 4 {
		t.Fatalf("expected 4 snapshots created, got %d", len(recKC.createdSnaps))
	}
	seen := map[string]struct{}{}
	for _, sn := range recKC.createdSnaps {
		if len(sn.Metadata.Name) > 63 {
			t.Fatalf("snapshot name exceeds 63 chars: %q (%d)", sn.Metadata.Name, len(sn.Metadata.Name))
		}
		if _, dup := seen[sn.Metadata.Name]; dup {
			t.Fatalf("snapshot name collision: %q", sn.Metadata.Name)
		}
		seen[sn.Metadata.Name] = struct{}{}
	}
}

func TestReconciler_PodBoxKubeEventEmission(t *testing.T) {
	ctx := context.Background()
	mk := controller.NewMemoryKubeClient()
	r := controller.NewReconciler(
		controller.WithKubeClient(mk),
		controller.WithNamespace("cubepod-workloads"),
	)

	spec := v1alpha1.PodBoxSpec{
		TemplateRef:      "ubuntu:24.04",
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
		Lifecycle: v1alpha1.LifecyclePolicy{
			IdleTimeoutSeconds: 10,
			PausedTTLSeconds:   20,
		},
	}
	if _, err := r.Reconcile(ctx, "sbx-evt-1", spec); err != nil {
		t.Fatalf("create Reconcile: %v", err)
	}
	// Idempotent Reconcile in the same phase must not emit a duplicate Event.
	if _, err := r.Reconcile(ctx, "sbx-evt-1", spec); err != nil {
		t.Fatalf("repeat Reconcile: %v", err)
	}
	if _, err := r.Pause(ctx, "sbx-evt-1"); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if _, err := r.Reconcile(ctx, "sbx-evt-1", spec); err != nil {
		t.Fatalf("resume Reconcile: %v", err)
	}

	// Idle-timeout pause and PausedTTL expiration via ReapIdle.
	t0 := time.Now().UTC().Add(-100 * time.Second)
	if err := r.TouchActivity("sbx-evt-1", t0); err != nil {
		t.Fatalf("TouchActivity: %v", err)
	}
	paused, _ := r.ReapIdle(ctx, t0.Add(15*time.Second))
	if len(paused) != 1 || paused[0] != "sbx-evt-1" {
		t.Fatalf("expected sbx-evt-1 idle-paused, got %v", paused)
	}
	_, terminated := r.ReapIdle(ctx, t0.Add(60*time.Second))
	if len(terminated) != 1 || terminated[0] != "sbx-evt-1" {
		t.Fatalf("expected sbx-evt-1 ttl-terminated, got %v", terminated)
	}
	if err := r.DeleteBox(ctx, "sbx-evt-1", true); err != nil {
		t.Fatalf("DeleteBox: %v", err)
	}

	evs, err := mk.ListKubeEvents(ctx, "cubepod-workloads",
		controller.PodBoxEventResourceLabel+"="+controller.PodBoxEventResourceValue+","+
			controller.PodBoxEventSandboxLabel+"=sbx-evt-1,"+
			controller.PodBoxEventSourceLabel+"="+controller.PodBoxEventSourceValue)
	if err != nil {
		t.Fatalf("ListKubeEvents: %v", err)
	}
	wantReasons := []string{
		controller.PodBoxEventReasonRunning,
		controller.PodBoxEventReasonPaused,
		controller.PodBoxEventReasonRunning,
		controller.PodBoxEventReasonIdlePaused,
		controller.PodBoxEventReasonPausedTTLExpired,
		controller.PodBoxEventReasonDeleted,
	}
	if len(evs) != len(wantReasons) {
		t.Fatalf("got %d PodBox Events (%+v); want %d (%v)", len(evs), evs, len(wantReasons), wantReasons)
	}
	for i, want := range wantReasons {
		if evs[i].Reason != want {
			t.Fatalf("event[%d].Reason = %q; want %q", i, evs[i].Reason, want)
		}
		if evs[i].InvolvedObject.Kind != "PodBox" || evs[i].InvolvedObject.Name != "sbx-evt-1" || evs[i].InvolvedObject.Namespace != "cubepod-workloads" {
			t.Fatalf("event[%d] unexpected involvedObject: %+v", i, evs[i].InvolvedObject)
		}
	}

	// WithPodBoxEvents(false) suppresses emission.
	rSilent := controller.NewReconciler(
		controller.WithKubeClient(mk),
		controller.WithNamespace("cubepod-workloads"),
		controller.WithPodBoxEvents(false),
	)
	if _, err := rSilent.Reconcile(ctx, "sbx-evt-silent", spec); err != nil {
		t.Fatalf("silent Reconcile: %v", err)
	}
	if silentEvs, _ := mk.ListKubeEvents(ctx, "cubepod-workloads", controller.PodBoxEventSandboxLabel+"=sbx-evt-silent"); len(silentEvs) != 0 {
		t.Fatalf("expected 0 events when WithPodBoxEvents(false), got %d", len(silentEvs))
	}
}

func TestReconcileProvisioning_PromotesReadyPodAndSkipsNotReady(t *testing.T) {
	ctx := context.Background()
	kc := controller.NewMemoryKubeClient()
	r := controller.NewReconciler(controller.WithKubeClient(kc), controller.WithNamespace("default"))

	now := time.Now().UTC()
	pausedAt := now.Add(-5 * time.Minute)

	// 1. Ready pod: should be promoted to Running with PodIP and cleared PausedAt.
	if err := kc.UpsertPodBox(ctx, v1alpha1.PodBox{
		APIVersion: "cubepod.io/v1alpha1",
		Kind:       "PodBox",
		Metadata:   v1alpha1.ObjectMeta{Name: "box-ready", Namespace: "default"},
		Spec: v1alpha1.PodBoxSpec{
			TemplateRef:  "ubuntu:24.04",
			DesiredState: v1alpha1.DesiredStateRunning,
		},
		Status: v1alpha1.PodBoxStatus{
			Phase:    v1alpha1.PodBoxPhaseProvisioning,
			PodName:  "box-ready",
			PausedAt: &pausedAt,
		},
	}); err != nil {
		t.Fatalf("UpsertPodBox box-ready: %v", err)
	}
	kc.Pods["default/box-ready"] = controller.PodManifest{
		Name:      "box-ready",
		Namespace: "default",
		PodIP:     "10.1.2.3",
		NotReady:  false,
	}

	// 2. NotReady pod: should stay Provisioning.
	if err := kc.UpsertPodBox(ctx, v1alpha1.PodBox{
		APIVersion: "cubepod.io/v1alpha1",
		Kind:       "PodBox",
		Metadata:   v1alpha1.ObjectMeta{Name: "box-notready", Namespace: "default"},
		Spec: v1alpha1.PodBoxSpec{
			TemplateRef:  "ubuntu:24.04",
			DesiredState: v1alpha1.DesiredStateRunning,
		},
		Status: v1alpha1.PodBoxStatus{
			Phase:   v1alpha1.PodBoxPhaseProvisioning,
			PodName: "box-notready",
		},
	}); err != nil {
		t.Fatalf("UpsertPodBox box-notready: %v", err)
	}
	kc.Pods["default/box-notready"] = controller.PodManifest{
		Name:      "box-notready",
		Namespace: "default",
		PodIP:     "10.1.2.4",
		NotReady:  true,
	}

	// 3. Paused desired state: should stay Provisioning even if pod exists.
	if err := kc.UpsertPodBox(ctx, v1alpha1.PodBox{
		APIVersion: "cubepod.io/v1alpha1",
		Kind:       "PodBox",
		Metadata:   v1alpha1.ObjectMeta{Name: "box-paused-desired", Namespace: "default"},
		Spec: v1alpha1.PodBoxSpec{
			TemplateRef:  "ubuntu:24.04",
			DesiredState: v1alpha1.DesiredStatePaused,
		},
		Status: v1alpha1.PodBoxStatus{
			Phase:   v1alpha1.PodBoxPhaseProvisioning,
			PodName: "box-paused-desired",
		},
	}); err != nil {
		t.Fatalf("UpsertPodBox box-paused-desired: %v", err)
	}
	kc.Pods["default/box-paused-desired"] = controller.PodManifest{
		Name:      "box-paused-desired",
		Namespace: "default",
		PodIP:     "10.1.2.5",
		NotReady:  false,
	}

	if _, err := r.SyncFromKube(ctx); err != nil {
		t.Fatalf("SyncFromKube: %v", err)
	}

	promoted := r.ReconcileProvisioning(ctx, now)
	if len(promoted) != 1 || promoted[0] != "box-ready" {
		t.Fatalf("promoted = %v; want [box-ready]", promoted)
	}

	gotReady, err := kc.GetPodBox(ctx, "default", "box-ready")
	if err != nil {
		t.Fatalf("GetPodBox box-ready: %v", err)
	}
	if gotReady.Status.Phase != v1alpha1.PodBoxPhaseRunning {
		t.Fatalf("box-ready Phase = %q; want Running", gotReady.Status.Phase)
	}
	if gotReady.Status.PodIP != "10.1.2.3" {
		t.Fatalf("box-ready PodIP = %q; want 10.1.2.3", gotReady.Status.PodIP)
	}
	if gotReady.Status.PausedAt != nil {
		t.Fatalf("box-ready PausedAt = %v; want nil", gotReady.Status.PausedAt)
	}

	for _, name := range []string{"box-notready", "box-paused-desired"} {
		got, err := kc.GetPodBox(ctx, "default", name)
		if err != nil {
			t.Fatalf("GetPodBox %s: %v", name, err)
		}
		if got.Status.Phase != v1alpha1.PodBoxPhaseProvisioning {
			t.Fatalf("%s Phase = %q; want Provisioning", name, got.Status.Phase)
		}
	}
}

func TestReconcileProvisioning_TimesOutStuckProvisioning(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	kc := controller.NewMemoryKubeClient()
	r := controller.NewReconciler(controller.WithKubeClient(kc), controller.WithNamespace("default"))

	startedAt := time.Date(2026, 12, 7, 7, 48, 12, 0, time.UTC)
	if err := kc.UpsertPodBox(ctx, v1alpha1.PodBox{
		APIVersion: "cubepod.io/v1alpha1",
		Kind:       "PodBox",
		Metadata:   v1alpha1.ObjectMeta{Name: "box-stuck", Namespace: "default"},
		Spec: v1alpha1.PodBoxSpec{
			TemplateRef:  "ubuntu:24.04",
			DesiredState: v1alpha1.DesiredStateRunning,
		},
		Status: v1alpha1.PodBoxStatus{
			Phase:          v1alpha1.PodBoxPhaseProvisioning,
			PodName:        "box-stuck",
			LastActivityAt: &startedAt,
		},
	}); err != nil {
		t.Fatalf("UpsertPodBox box-stuck: %v", err)
	}
	kc.Pods["default/box-stuck"] = controller.PodManifest{
		Name:      "box-stuck",
		Namespace: "default",
		NotReady:  true,
	}

	if _, err := r.SyncFromKube(ctx); err != nil {
		t.Fatalf("SyncFromKube: %v", err)
	}

	// Before timeout, box-stuck stays Provisioning.
	r.ReconcileProvisioning(ctx, startedAt.Add(controller.DefaultProvisioningTimeout-time.Second))
	before, err := kc.GetPodBox(ctx, "default", "box-stuck")
	if err != nil {
		t.Fatalf("GetPodBox before timeout: %v", err)
	}
	if before.Status.Phase != v1alpha1.PodBoxPhaseProvisioning {
		t.Fatalf("before timeout Phase = %q; want Provisioning", before.Status.Phase)
	}

	// Once timeout elapses, box-stuck transitions to Failed and its Pod is deleted.
	r.ReconcileProvisioning(ctx, startedAt.Add(controller.DefaultProvisioningTimeout))
	after, err := kc.GetPodBox(ctx, "default", "box-stuck")
	if err != nil {
		t.Fatalf("GetPodBox after timeout: %v", err)
	}
	if after.Status.Phase != v1alpha1.PodBoxPhaseFailed {
		t.Fatalf("after timeout Phase = %q; want Failed", after.Status.Phase)
	}
	if after.Status.Reason != "ProvisioningTimeout" {
		t.Fatalf("after timeout Reason = %q; want ProvisioningTimeout", after.Status.Reason)
	}
	if _, podExists := kc.Pods["default/box-stuck"]; podExists {
		t.Fatalf("expected backing pod box-stuck to be deleted after ProvisioningTimeout")
	}
}

type conflictNoIPKubeClient struct {
	*controller.MemoryKubeClient
}

func (c *conflictNoIPKubeClient) EnsurePod(_ context.Context, _ controller.PodManifest) (string, error) {
	return "", controller.ErrPodAlreadyExists
}

func TestReconcile_ConflictWithoutIPStaysProvisioningUntilReady(t *testing.T) {
	ctx := context.Background()
	kc := &conflictNoIPKubeClient{MemoryKubeClient: controller.NewMemoryKubeClient()}
	r := controller.NewReconciler(controller.WithKubeClient(kc), controller.WithNamespace("default"))

	st, err := r.Reconcile(ctx, "box-conflict-no-ip", v1alpha1.PodBoxSpec{
		TemplateRef:  "ubuntu:24.04",
		DesiredState: v1alpha1.DesiredStateRunning,
	})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if st.Phase != v1alpha1.PodBoxPhaseProvisioning {
		t.Fatalf("Phase = %q; want Provisioning when PodIP is empty", st.Phase)
	}

	kc.Pods["default/box-conflict-no-ip"] = controller.PodManifest{
		Name:      "box-conflict-no-ip",
		Namespace: "default",
		PodIP:     "10.1.2.9",
		NotReady:  false,
	}
	promoted := r.ReconcileProvisioning(ctx, time.Now().UTC())
	if len(promoted) != 1 || promoted[0] != "box-conflict-no-ip" {
		t.Fatalf("promoted = %v; want [box-conflict-no-ip]", promoted)
	}
	got, _ := kc.GetPodBox(ctx, "default", "box-conflict-no-ip")
	if got.Status.Phase != v1alpha1.PodBoxPhaseRunning || got.Status.PodIP != "10.1.2.9" {
		t.Fatalf("after promote: Phase=%q PodIP=%q; want Running / 10.1.2.9", got.Status.Phase, got.Status.PodIP)
	}
}

func TestReapIdle_PersistsTerminatedToKube(t *testing.T) {
	ctx := context.Background()
	kc := controller.NewMemoryKubeClient()
	r := controller.NewReconciler(controller.WithKubeClient(kc), controller.WithNamespace("default"))

	if _, err := r.Reconcile(ctx, "box-ttl-persist", v1alpha1.PodBoxSpec{
		TemplateRef:  "ubuntu:24.04",
		DesiredState: v1alpha1.DesiredStateRunning,
		Lifecycle: v1alpha1.LifecyclePolicy{
			PausedTTLSeconds: 60,
		},
	}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if _, err := r.Pause(ctx, "box-ttl-persist"); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if err := r.SetPausedAt("box-ttl-persist", time.Now().UTC().Add(-5*time.Minute)); err != nil {
		t.Fatalf("SetPausedAt: %v", err)
	}

	_, terminated := r.ReapIdle(ctx, time.Now().UTC())
	if len(terminated) != 1 || terminated[0] != "box-ttl-persist" {
		t.Fatalf("terminated = %v; want [box-ttl-persist]", terminated)
	}

	kBox, err := kc.GetPodBox(ctx, "default", "box-ttl-persist")
	if err != nil {
		t.Fatalf("GetPodBox: %v", err)
	}
	if kBox.Status.Phase != v1alpha1.PodBoxPhaseTerminated {
		t.Fatalf("K8s Phase = %q; want Terminated", kBox.Status.Phase)
	}

	if _, err := r.SyncFromKube(ctx); err != nil {
		t.Fatalf("SyncFromKube: %v", err)
	}
	memBox, ok := r.GetBox("box-ttl-persist")
	if !ok || memBox.Phase != v1alpha1.PodBoxPhaseTerminated {
		t.Fatalf("mem Phase after SyncFromKube = %q; want Terminated", memBox.Phase)
	}
}

func TestReconcileProvisioning_RedrivesMissingPodAndEmptyPodName(t *testing.T) {
	ctx := context.Background()
	kc := controller.NewMemoryKubeClient()
	r := controller.NewReconciler(controller.WithKubeClient(kc), controller.WithNamespace("default"))

	for _, tc := range []struct {
		name    string
		podName string
	}{
		{name: "box-empty-podname", podName: ""},
		{name: "box-missing-pod", podName: "box-missing-pod"},
	} {
		if err := kc.UpsertPodBox(ctx, v1alpha1.PodBox{
			APIVersion: "cubepod.io/v1alpha1",
			Kind:       "PodBox",
			Metadata:   v1alpha1.ObjectMeta{Name: tc.name, Namespace: "default"},
			Spec: v1alpha1.PodBoxSpec{
				TemplateRef:  "ubuntu:24.04",
				DesiredState: v1alpha1.DesiredStateRunning,
			},
			Status: v1alpha1.PodBoxStatus{
				Phase:   v1alpha1.PodBoxPhaseProvisioning,
				PodName: tc.podName,
			},
		}); err != nil {
			t.Fatalf("UpsertPodBox %s: %v", tc.name, err)
		}
	}

	if _, err := r.SyncFromKube(ctx); err != nil {
		t.Fatalf("SyncFromKube: %v", err)
	}

	promoted := r.ReconcileProvisioning(ctx, time.Now().UTC())
	if len(promoted) != 2 || promoted[0] != "box-empty-podname" || promoted[1] != "box-missing-pod" {
		t.Fatalf("promoted = %v; want [box-empty-podname box-missing-pod]", promoted)
	}

	for _, name := range promoted {
		got, err := kc.GetPodBox(ctx, "default", name)
		if err != nil {
			t.Fatalf("GetPodBox %s: %v", name, err)
		}
		if got.Status.Phase != v1alpha1.PodBoxPhaseRunning || got.Status.PodIP == "" {
			t.Fatalf("%s Phase=%q PodIP=%q; want Running with PodIP", name, got.Status.Phase, got.Status.PodIP)
		}
	}
}

func TestReconcile_TerminatedCannotBeResurrected(t *testing.T) {
	ctx := context.Background()
	kc := controller.NewMemoryKubeClient()
	r := controller.NewReconciler(controller.WithKubeClient(kc), controller.WithNamespace("default"))

	spec := v1alpha1.PodBoxSpec{
		TemplateRef:  "ubuntu:24.04",
		DesiredState: v1alpha1.DesiredStateRunning,
		Lifecycle: v1alpha1.LifecyclePolicy{
			PausedTTLSeconds: 60,
		},
	}
	if _, err := r.Reconcile(ctx, "box-term-guard", spec); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if _, err := r.Pause(ctx, "box-term-guard"); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if err := r.SetPausedAt("box-term-guard", time.Now().UTC().Add(-5*time.Minute)); err != nil {
		t.Fatalf("SetPausedAt: %v", err)
	}

	_, terminated := r.ReapIdle(ctx, time.Now().UTC())
	if len(terminated) != 1 || terminated[0] != "box-term-guard" {
		t.Fatalf("terminated = %v; want [box-term-guard]", terminated)
	}

	// Re-reconciling with DesiredStatePaused or DesiredStateRunning must NOT resurrect Terminated.
	pausedSpec := spec
	pausedSpec.DesiredState = v1alpha1.DesiredStatePaused
	st1, err := r.Reconcile(ctx, "box-term-guard", pausedSpec)
	if err != nil {
		t.Fatalf("Reconcile(Paused) on Terminated: %v", err)
	}
	if st1.Phase != v1alpha1.PodBoxPhaseTerminated {
		t.Fatalf("Phase after Reconcile(Paused) = %q; want Terminated", st1.Phase)
	}

	st2, err := r.Reconcile(ctx, "box-term-guard", spec)
	if err != nil {
		t.Fatalf("Reconcile(Running) on Terminated: %v", err)
	}
	if st2.Phase != v1alpha1.PodBoxPhaseTerminated {
		t.Fatalf("Phase after Reconcile(Running) = %q; want Terminated", st2.Phase)
	}
}

type noIPWarmPodKubeClient struct {
	*controller.MemoryKubeClient
	returnIP string
}

func (c *noIPWarmPodKubeClient) EnsurePod(ctx context.Context, pod controller.PodManifest) (string, error) {
	_, err := c.MemoryKubeClient.EnsurePod(ctx, pod)
	return c.returnIP, err
}

func TestWarmPool_DoesNotClaimEntryWithoutPodIP(t *testing.T) {
	ctx := context.Background()
	mem := controller.NewMemoryKubeClient()
	kc := &noIPWarmPodKubeClient{MemoryKubeClient: mem, returnIP: ""}
	r := controller.NewReconciler(controller.WithKubeClient(kc), controller.WithNamespace("default"))

	poolSpec := v1alpha1.PodWarmPoolSpec{
		TemplateRef: "ubuntu:24.04",
		Replicas:    1,
	}
	st, err := r.ReconcileWarmPool(ctx, "no-ip-pool", poolSpec)
	if err != nil {
		t.Fatalf("ReconcileWarmPool: %v", err)
	}
	if st.ReadyReplicas != 0 || st.AvailableReplicas != 0 {
		t.Fatalf("expected 0 ready/available replicas when PodIP is empty, got %+v", st)
	}

	entries := r.GetWarmPoolEntries("no-ip-pool")
	if len(entries) != 1 || !entries[0].NotReady || entries[0].PodIP != "" {
		t.Fatalf("expected 1 unready entry without PodIP, got %+v", entries)
	}
	if poolName := r.FindAvailableWarmPool("ubuntu:24.04"); poolName != "" {
		t.Fatalf("expected FindAvailableWarmPool to return empty when entry has no PodIP, got %q", poolName)
	}
	if readyCnt := r.WarmPoolReadyCount(); readyCnt != 0 {
		t.Fatalf("expected WarmPoolReadyCount=0 when entry has no PodIP, got %d", readyCnt)
	}

	// SyncFromKube with empty PodIP must keep NotReady=true and ready count=0.
	delete(mem.IPs, "default/"+entries[0].PodName)
	pEmpty := mem.Pods["default/"+entries[0].PodName]
	pEmpty.PodIP = ""
	pEmpty.NotReady = false
	mem.Pods["default/"+entries[0].PodName] = pEmpty
	if _, err := r.SyncFromKube(ctx); err != nil {
		t.Fatalf("SyncFromKube(empty IP): %v", err)
	}
	if readyCnt := r.WarmPoolReadyCount(); readyCnt != 0 {
		t.Fatalf("expected WarmPoolReadyCount=0 after SyncFromKube with empty PodIP, got %d", readyCnt)
	}
	if poolName := r.FindAvailableWarmPool("ubuntu:24.04"); poolName != "" {
		t.Fatalf("expected FindAvailableWarmPool empty after SyncFromKube with empty PodIP, got %q", poolName)
	}

	if _, err := r.ClaimWarmPod(ctx, "no-ip-pool", "box-should-not-claim"); err == nil {
		t.Fatalf("expected ClaimWarmPod to fail when standby entry has no PodIP")
	}

	// Simulate pod becoming ready with PodIP and SyncFromKube observing it.
	p := mem.Pods["default/"+entries[0].PodName]
	p.PodIP = "10.244.0.77"
	p.NotReady = false
	mem.Pods["default/"+entries[0].PodName] = p
	if _, err := r.SyncFromKube(ctx); err != nil {
		t.Fatalf("SyncFromKube: %v", err)
	}

	claimed, err := r.ClaimWarmPod(ctx, "no-ip-pool", "box-claimed-after-ready")
	if err != nil {
		t.Fatalf("ClaimWarmPod after ready failed: %v", err)
	}
	if claimed.PodIP != "10.244.0.77" {
		t.Fatalf("claimed PodIP = %q; want 10.244.0.77", claimed.PodIP)
	}
}

func TestMarkFailed_SyncsMemoryClearsLeaseAndBlocksResurrection(t *testing.T) {
	ctx := context.Background()
	kc := controller.NewMemoryKubeClient()
	r := controller.NewReconciler(controller.WithKubeClient(kc), controller.WithNamespace("default"))

	spec := v1alpha1.PodBoxSpec{
		TemplateRef:  "ubuntu:24.04",
		DesiredState: v1alpha1.DesiredStateRunning,
	}
	if _, err := r.Reconcile(ctx, "box-fail-lease", spec); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if err := r.AcquireLease("box-fail-lease", time.Now().UTC().Add(10*time.Minute)); err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}

	if err := r.MarkFailed(ctx, "box-fail-lease", "TemplateReadyProbeTimedOut", "ready cmd timed out"); err != nil {
		t.Fatalf("MarkFailed: %v", err)
	}

	memBox, ok := r.GetBox("box-fail-lease")
	if !ok || memBox.Phase != v1alpha1.PodBoxPhaseFailed || memBox.Reason != "TemplateReadyProbeTimedOut" {
		t.Fatalf("memBox = %+v; want Phase=Failed", memBox)
	}
	memSpec, ok := r.GetBoxSpec("box-fail-lease")
	if !ok || memSpec.Lifecycle.LeaseExpiresAt != nil {
		t.Fatalf("expected LeaseExpiresAt cleared on Failed box, got %+v", memSpec.Lifecycle.LeaseExpiresAt)
	}
	if err := r.AcquireLease("box-fail-lease", time.Now().UTC().Add(time.Minute)); err == nil {
		t.Fatalf("expected AcquireLease on Failed box to fail")
	}

	kBox, err := kc.GetPodBox(ctx, "default", "box-fail-lease")
	if err != nil {
		t.Fatalf("GetPodBox: %v", err)
	}
	if kBox.Status.Phase != v1alpha1.PodBoxPhaseFailed || kBox.Spec.Lifecycle.LeaseExpiresAt != nil {
		t.Fatalf("kBox = %+v; want Failed with nil LeaseExpiresAt", kBox)
	}

	// Reconciling without a RootfsGeneration bump must preserve Failed.
	stAfter, err := r.Reconcile(ctx, "box-fail-lease", spec)
	if err != nil {
		t.Fatalf("Reconcile on Failed: %v", err)
	}
	if stAfter.Phase != v1alpha1.PodBoxPhaseFailed {
		t.Fatalf("Phase after Reconcile = %q; want Failed", stAfter.Phase)
	}

	// Explicit Pause on a leased Running box must also clear LeaseExpiresAt.
	if _, err := r.Reconcile(ctx, "box-pause-lease", spec); err != nil {
		t.Fatalf("Reconcile(box-pause-lease): %v", err)
	}
	if err := r.AcquireLease("box-pause-lease", time.Now().UTC().Add(10*time.Minute)); err != nil {
		t.Fatalf("AcquireLease(box-pause-lease): %v", err)
	}
	if _, err := r.Pause(ctx, "box-pause-lease"); err != nil {
		t.Fatalf("Pause(box-pause-lease): %v", err)
	}
	pausedSpec, ok := r.GetBoxSpec("box-pause-lease")
	if !ok || pausedSpec.Lifecycle.LeaseExpiresAt != nil {
		t.Fatalf("expected LeaseExpiresAt cleared on Pause, got %+v", pausedSpec.Lifecycle.LeaseExpiresAt)
	}

	// MarkFailed cache-miss fallback persists both Phase=Failed and cleared LeaseExpiresAt.
	exp := time.Now().UTC().Add(10 * time.Minute)
	if err := kc.UpsertPodBox(ctx, v1alpha1.PodBox{
		APIVersion: "cubepod.io/v1alpha1",
		Kind:       "PodBox",
		Metadata:   v1alpha1.ObjectMeta{Name: "box-fallback-fail", Namespace: "default"},
		Spec: v1alpha1.PodBoxSpec{
			TemplateRef:  "ubuntu:24.04",
			DesiredState: v1alpha1.DesiredStateRunning,
			Lifecycle:    v1alpha1.LifecyclePolicy{LeaseExpiresAt: &exp},
		},
		Status: v1alpha1.PodBoxStatus{Phase: v1alpha1.PodBoxPhaseRunning},
	}); err != nil {
		t.Fatalf("UpsertPodBox(box-fallback-fail): %v", err)
	}
	rFresh := controller.NewReconciler(controller.WithKubeClient(kc), controller.WithNamespace("default"))
	if err := rFresh.MarkFailed(ctx, "box-fallback-fail", "ProbeTimeout", ""); err != nil {
		t.Fatalf("MarkFailed fallback: %v", err)
	}
	fbBox, err := kc.GetPodBox(ctx, "default", "box-fallback-fail")
	if err != nil {
		t.Fatalf("GetPodBox(box-fallback-fail): %v", err)
	}
	if fbBox.Status.Phase != v1alpha1.PodBoxPhaseFailed || fbBox.Spec.Lifecycle.LeaseExpiresAt != nil {
		t.Fatalf("fallback box = %+v; want Failed with nil LeaseExpiresAt", fbBox)
	}

	// MarkFailed must not overwrite Terminated.
	if err := kc.UpsertPodBox(ctx, v1alpha1.PodBox{
		APIVersion: "cubepod.io/v1alpha1",
		Kind:       "PodBox",
		Metadata:   v1alpha1.ObjectMeta{Name: "box-term-no-fail", Namespace: "default"},
		Spec:       v1alpha1.PodBoxSpec{TemplateRef: "ubuntu:24.04", DesiredState: v1alpha1.DesiredStatePaused},
		Status:     v1alpha1.PodBoxStatus{Phase: v1alpha1.PodBoxPhaseTerminated},
	}); err != nil {
		t.Fatalf("UpsertPodBox(box-term-no-fail): %v", err)
	}
	if err := rFresh.MarkFailed(ctx, "box-term-no-fail", "ProbeTimeout", ""); err != nil {
		t.Fatalf("MarkFailed on Terminated: %v", err)
	}
	termBox, err := kc.GetPodBox(ctx, "default", "box-term-no-fail")
	if err != nil {
		t.Fatalf("GetPodBox(box-term-no-fail): %v", err)
	}
	if termBox.Status.Phase != v1alpha1.PodBoxPhaseTerminated {
		t.Fatalf("Terminated box phase = %q; want Terminated", termBox.Status.Phase)
	}
}

func TestReconciler_BlockWorkspaceVolume_FencingDeleteProtectionForkAndReapIdle(t *testing.T) {
	ctx := context.Background()
	kc := controller.NewMemoryKubeClient()
	r := controller.NewReconciler(
		controller.WithKubeClient(kc),
		controller.WithNamespace("cubepod-workloads"),
	)

	volID := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	volPVC := "vol-" + volID
	nowStr := time.Now().UTC().Format(time.RFC3339Nano)

	// 1. Pre-provision managed block PVC with cubepod-volumes ownership labels and lease for box-1.
	if err := kc.EnsurePVC(ctx, controller.BlockPVCManifest{
		Name:             volPVC,
		Namespace:        "cubepod-workloads",
		StorageClassName: "standard",
		VolumeMode:       "Block",
		Size:             "20Gi",
		AccessModes:      []string{"ReadWriteOnce"},
		Labels: map[string]string{
			controller.PVCLabelVolumeID:  volID,
			controller.PVCLabelManagedBy: controller.PVCLabelManagedByVolumes,
		},
		Annotations: map[string]string{
			controller.PVCAnnotationAttachedSandbox: "box-1",
			controller.PVCAnnotationAttachedAt:      nowStr,
		},
	}); err != nil {
		t.Fatalf("EnsurePVC(%s): %v", volPVC, err)
	}

	spec1 := v1alpha1.PodBoxSpec{
		TemplateRef:  "ubuntu:24.04",
		DesiredState: v1alpha1.DesiredStateRunning,
		Lifecycle:    v1alpha1.LifecyclePolicy{PausedTTLSeconds: 10},
		VolumeMounts: []v1alpha1.VolumeMount{
			{
				VolumeID: volID,
				Type:     v1alpha1.VolumeTypeBlock,
				PVCName:  volPVC,
				Path:     "/workspace",
			},
		},
	}

	st1, err := r.Reconcile(ctx, "box-1", spec1)
	if err != nil {
		t.Fatalf("Reconcile(box-1): %v", err)
	}
	if st1.Phase != v1alpha1.PodBoxPhaseRunning || st1.WorkspacePVCName != volPVC {
		t.Fatalf("st1 = %+v; want Running with WorkspacePVCName=%s", st1, volPVC)
	}
	if _, leaked := kc.GetPVC("cubepod-workloads", "box-1-workspace-pvc"); leaked {
		t.Fatal("ephemeral box-1-workspace-pvc must not be created when managed block mount is present")
	}

	// 2. Controller Fencing Check: box-2 attempting to start with the same PVC while lease is held by box-1
	// MUST fail with WorkspaceVolumeLeaseLost and transition to Failed without starting a Pod.
	_, err = r.Reconcile(ctx, "box-2", spec1)
	if err == nil {
		t.Fatal("expected Reconcile(box-2) to fail controller fencing check")
	}
	st2, ok := r.GetBox("box-2")
	if !ok || st2.Phase != v1alpha1.PodBoxPhaseFailed || st2.Reason != controller.ReasonWorkspaceVolumeLeaseLost {
		t.Fatalf("st2 = %+v (ok=%v); want Phase=Failed Reason=%s", st2, ok, controller.ReasonWorkspaceVolumeLeaseLost)
	}

	// 3. ForkFrom box-1 creates an independent child workspace PVC and does NOT inherit the block volume.
	forkSpec := v1alpha1.PodBoxSpec{
		TemplateRef:  "ubuntu:24.04",
		DesiredState: v1alpha1.DesiredStateRunning,
		ForkFrom:     &v1alpha1.ForkSource{PodBoxName: "box-1"},
	}
	forkSt, err := r.Reconcile(ctx, "box-fork", forkSpec)
	if err != nil {
		t.Fatalf("Reconcile(box-fork): %v", err)
	}
	if forkSt.WorkspacePVCName != "box-fork-workspace-pvc" {
		t.Fatalf("forkSt.WorkspacePVCName = %q; want box-fork-workspace-pvc", forkSt.WorkspacePVCName)
	}

	// 4. Pause box-1, then expire PausedTTL via ReapIdle -> Terminated must clear the PVC attach lease.
	spec1Paused := spec1
	spec1Paused.DesiredState = v1alpha1.DesiredStatePaused
	if _, err := r.Reconcile(ctx, "box-1", spec1Paused); err != nil {
		t.Fatalf("Pause(box-1): %v", err)
	}
	_, terminated := r.ReapIdle(ctx, time.Now().UTC().Add(30*time.Second))
	if len(terminated) != 1 || terminated[0] != "box-1" {
		t.Fatalf("ReapIdle terminated = %v; want [box-1]", terminated)
	}
	pvcAfterReap, err := kc.GetPVCManifest(ctx, "cubepod-workloads", volPVC)
	if err != nil {
		t.Fatalf("GetPVCManifest after ReapIdle: %v", err)
	}
	if holder := pvcAfterReap.Annotations[controller.PVCAnnotationAttachedSandbox]; holder != "" {
		t.Fatalf("expected ReapIdle to clear attached-sandbox annotation, got %q", holder)
	}

	// 5. Re-acquire lease for box-3, reconcile Running, then DeleteBox with deleteVolumes=true:
	// managed block PVC MUST be preserved and its lease cleared.
	_, err = kc.UpdatePVCAnnotationsCAS(ctx, "cubepod-workloads", volPVC, pvcAfterReap.ResourceVersion, map[string]string{
		controller.PVCAnnotationAttachedSandbox: "box-3",
		controller.PVCAnnotationAttachedAt:      nowStr,
	})
	if err != nil {
		t.Fatalf("UpdatePVCAnnotationsCAS(box-3): %v", err)
	}
	if _, err := r.Reconcile(ctx, "box-3", spec1); err != nil {
		t.Fatalf("Reconcile(box-3): %v", err)
	}
	if err := r.DeleteBox(ctx, "box-3", true); err != nil {
		t.Fatalf("DeleteBox(box-3, deleteVolumes=true): %v", err)
	}
	pvcAfterDel, err := kc.GetPVCManifest(ctx, "cubepod-workloads", volPVC)
	if err != nil {
		t.Fatalf("managed block PVC %s must NOT be deleted by DeleteBox(deleteVolumes=true): %v", volPVC, err)
	}
	if holder := pvcAfterDel.Annotations[controller.PVCAnnotationAttachedSandbox]; holder != "" {
		t.Fatalf("expected DeleteBox to clear attached-sandbox annotation, got %q", holder)
	}

	// 6. Mode 1 in-place adopted legacy PVC (<sanitized>-workspace-pvc) with cubepod-volumes label
	// must also survive DeleteBox(deleteVolumes=true) even on !hasSpec cache-miss after controller restart.
	adoptedPVC := "legacy-user-ws-workspace-pvc"
	if err := kc.EnsurePVC(ctx, controller.BlockPVCManifest{
		Name:        adoptedPVC,
		Namespace:   "cubepod-workloads",
		VolumeMode:  "Block",
		Size:        "20Gi",
		AccessModes: []string{"ReadWriteOnce"},
		Labels: map[string]string{
			controller.PVCLabelVolumeID:  "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			controller.PVCLabelManagedBy: controller.PVCLabelManagedByVolumes,
		},
	}); err != nil {
		t.Fatalf("EnsurePVC(%s): %v", adoptedPVC, err)
	}
	if err := kc.UpsertPodBox(ctx, v1alpha1.PodBox{
		APIVersion: "cubepod.io/v1alpha1",
		Kind:       "PodBox",
		Metadata:   v1alpha1.ObjectMeta{Name: "box-adopted", Namespace: "cubepod-workloads"},
		Status: v1alpha1.PodBoxStatus{
			Phase:            v1alpha1.PodBoxPhaseRunning,
			RootfsPVCName:    "box-adopted-rootfs-pvc",
			WorkspacePVCName: adoptedPVC,
		},
	}); err != nil {
		t.Fatalf("UpsertPodBox(box-adopted): %v", err)
	}
	rRestarted := controller.NewReconciler(
		controller.WithKubeClient(kc),
		controller.WithNamespace("cubepod-workloads"),
	)
	if _, err := rRestarted.SyncFromKube(ctx); err != nil {
		t.Fatalf("SyncFromKube: %v", err)
	}
	if err := rRestarted.DeleteBox(ctx, "box-adopted", true); err != nil {
		t.Fatalf("DeleteBox(box-adopted, true): %v", err)
	}
	if _, err := kc.GetPVCManifest(ctx, "cubepod-workloads", adoptedPVC); err != nil {
		t.Fatalf("adopted legacy PVC %s with cubepod-volumes label must survive DeleteBox(!hasSpec, deleteVolumes=true): %v", adoptedPVC, err)
	}
}

type blockingBoxEnsurePodClient struct {
	*controller.MemoryKubeClient
	slowPodName string
	enteredSlow chan struct{}
	releaseSlow chan struct{}
	once        sync.Once
}

func (b *blockingBoxEnsurePodClient) EnsurePod(ctx context.Context, pod controller.PodManifest) (string, error) {
	if pod.Name == b.slowPodName {
		b.once.Do(func() { close(b.enteredSlow) })
		select {
		case <-b.releaseSlow:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	return b.MemoryKubeClient.EnsurePod(ctx, pod)
}

func TestReconcile_ConcurrentDistinctBoxesNoGlobalLock(t *testing.T) {
	client := &blockingBoxEnsurePodClient{
		MemoryKubeClient: controller.NewMemoryKubeClient(),
		slowPodName:      "box-slow",
		enteredSlow:      make(chan struct{}),
		releaseSlow:      make(chan struct{}),
	}
	r := controller.NewReconciler(
		controller.WithKubeClient(client),
		controller.WithNamespace("cubepod-workloads"),
	)
	r.RegisterTemplate("tpl-concurrent", sampleTemplate())
	spec := v1alpha1.PodBoxSpec{
		TemplateRef:      "tpl-concurrent",
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
	}

	var slowErr error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, slowErr = r.Reconcile(context.Background(), "box-slow", spec)
	}()

	select {
	case <-client.enteredSlow:
	case <-time.After(2 * time.Second):
		t.Fatal("box-slow did not enter EnsurePod in time")
	}

	// box-fast must finish reconciling without waiting for box-slow's EnsurePod I/O.
	fastDone := make(chan error, 1)
	go func() {
		_, err := r.Reconcile(context.Background(), "box-fast", spec)
		fastDone <- err
	}()
	select {
	case err := <-fastDone:
		if err != nil {
			t.Fatalf("box-fast Reconcile failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		close(client.releaseSlow)
		t.Fatal("box-fast Reconcile blocked behind box-slow's K8s I/O (global lock regression)")
	}

	close(client.releaseSlow)
	wg.Wait()
	if slowErr != nil {
		t.Fatalf("box-slow Reconcile failed: %v", slowErr)
	}
}

type parallelPrepareProbeClient struct {
	*controller.MemoryKubeClient
	inflight atomic.Int32
	peak     atomic.Int32
	barrier  chan struct{}
	once     sync.Once
}

func (p *parallelPrepareProbeClient) recordOverlap() {
	cur := p.inflight.Add(1)
	defer p.inflight.Add(-1)
	for {
		prev := p.peak.Load()
		if cur <= prev || p.peak.CompareAndSwap(prev, cur) {
			break
		}
	}
	if cur >= 2 {
		p.once.Do(func() { close(p.barrier) })
	} else {
		select {
		case <-p.barrier:
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (p *parallelPrepareProbeClient) EnsurePVC(ctx context.Context, pvc controller.BlockPVCManifest) error {
	p.recordOverlap()
	return p.MemoryKubeClient.EnsurePVC(ctx, pvc)
}

func (p *parallelPrepareProbeClient) EnsureSecret(ctx context.Context, secret controller.KubeSecret) error {
	p.recordOverlap()
	return p.MemoryKubeClient.EnsureSecret(ctx, secret)
}

func (p *parallelPrepareProbeClient) CreateSecret(ctx context.Context, secret controller.KubeSecret) error {
	p.recordOverlap()
	return p.MemoryKubeClient.CreateSecret(ctx, secret)
}

func TestReconcile_ParallelPreparePVCsAndSecrets(t *testing.T) {
	ca, err := egress.NewCA()
	if err != nil {
		t.Fatalf("NewCA failed: %v", err)
	}
	client := &parallelPrepareProbeClient{
		MemoryKubeClient: controller.NewMemoryKubeClient(),
		barrier:          make(chan struct{}),
	}
	r := controller.NewReconciler(
		controller.WithKubeClient(client),
		controller.WithNamespace("cubepod-workloads"),
		controller.WithEgressCA(ca),
	)
	tpl := sampleTemplate()
	tpl.Egress.Enabled = true
	r.RegisterTemplate("tpl-parallel", tpl)
	spec := v1alpha1.PodBoxSpec{
		TemplateRef:      "tpl-parallel",
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
	}

	if _, err := r.Reconcile(context.Background(), "box-parallel", spec); err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}
	if peak := client.peak.Load(); peak < 2 {
		t.Fatalf("expected PVC and Secret preparation to run in parallel (peak inflight >= 2), got %d", peak)
	}
}

func TestReconcile_EgressCertRotationWhenNearExpiry(t *testing.T) {
	ca, err := egress.NewCA()
	if err != nil {
		t.Fatalf("NewCA failed: %v", err)
	}
	memKube := controller.NewMemoryKubeClient()
	r := controller.NewReconciler(
		controller.WithKubeClient(memKube),
		controller.WithNamespace("cubepod-workloads"),
		controller.WithEgressCA(ca),
	)
	tpl := sampleTemplate()
	tpl.Egress.Enabled = true
	r.RegisterTemplate("tpl-rotate", tpl)
	spec := v1alpha1.PodBoxSpec{
		TemplateRef:      "tpl-rotate",
		DesiredState:     v1alpha1.DesiredStateRunning,
		RootfsGeneration: 1,
	}

	ctx := context.Background()
	boxName := "box-cert-rotate"
	if _, err := r.Reconcile(ctx, boxName, spec); err != nil {
		t.Fatalf("initial Reconcile failed: %v", err)
	}
	if _, err := r.Pause(ctx, boxName); err != nil {
		t.Fatalf("Pause failed: %v", err)
	}

	// Replace tls.crt/tls.key with a short-lived cert (10m TTL < 1h rotation margin).
	shortCert, shortKey, err := ca.MintSandboxCert(boxName, 10*time.Minute)
	if err != nil {
		t.Fatalf("MintSandboxCert failed: %v", err)
	}
	sec, err := memKube.GetSecret(ctx, "cubepod-workloads", boxName+"-egress-mtls")
	if err != nil {
		t.Fatalf("GetSecret failed: %v", err)
	}
	sec.Data["tls.crt"] = shortCert
	sec.Data["tls.key"] = shortKey
	if err := memKube.DeleteSecret(ctx, "cubepod-workloads", boxName+"-egress-mtls"); err != nil {
		t.Fatalf("DeleteSecret failed: %v", err)
	}
	if err := memKube.CreateSecret(ctx, *sec); err != nil {
		t.Fatalf("CreateSecret failed: %v", err)
	}

	if _, err := r.Reconcile(ctx, boxName, spec); err != nil {
		t.Fatalf("Resume Reconcile failed: %v", err)
	}
	rotated, err := memKube.GetSecret(ctx, "cubepod-workloads", boxName+"-egress-mtls")
	if err != nil {
		t.Fatalf("GetSecret after resume failed: %v", err)
	}
	if bytes.Equal(rotated.Data["tls.crt"], shortCert) {
		t.Fatal("expected near-expiry tls.crt (<1h remaining) to be rotated on Resume")
	}
}

func TestReconcileRunningPodIPs_SyncsDriftedPodIP(t *testing.T) {
	ctx := context.Background()
	kc := controller.NewMemoryKubeClient()
	r := controller.NewReconciler(
		controller.WithKubeClient(kc),
		controller.WithNamespace("cubepod-workloads"),
	)

	// 1. Cold-started running sandbox whose backing Pod IP drifts.
	coldSpec := v1alpha1.PodBoxSpec{
		TemplateRef:  "ubuntu:24.04",
		DesiredState: v1alpha1.DesiredStateRunning,
	}
	coldStatus, err := r.Reconcile(ctx, "box-cold-drift", coldSpec)
	if err != nil {
		t.Fatalf("Reconcile cold box: %v", err)
	}
	if coldStatus.PodIP == "" {
		t.Fatal("expected non-empty initial PodIP for cold box")
	}

	// 2. Warmpool-claimed running sandbox whose backing Pod IP drifts.
	if _, err := r.ReconcileWarmPool(ctx, "drift-pool", v1alpha1.PodWarmPoolSpec{
		TemplateRef: "ubuntu:24.04",
		Replicas:    1,
	}); err != nil {
		t.Fatalf("ReconcileWarmPool: %v", err)
	}
	warmStatus, err := r.Reconcile(ctx, "box-warm-drift", v1alpha1.PodBoxSpec{
		TemplateRef:  "ubuntu:24.04",
		WarmPoolRef:  "drift-pool",
		DesiredState: v1alpha1.DesiredStateRunning,
	})
	if err != nil {
		t.Fatalf("Reconcile warm box: %v", err)
	}
	if warmStatus.PodName == "" || warmStatus.PodIP == "" {
		t.Fatalf("expected warm box PodName and PodIP, got %+v", warmStatus)
	}

	// 3. Paused sandbox should NOT be synced.
	if _, err := r.Reconcile(ctx, "box-paused", coldSpec); err != nil {
		t.Fatalf("Reconcile paused box: %v", err)
	}
	if _, err := r.Pause(ctx, "box-paused"); err != nil {
		t.Fatalf("Pause box-paused: %v", err)
	}

	// Simulate Pod IP drift in Kubernetes for both running pods.
	coldPod := kc.Pods["cubepod-workloads/"+coldStatus.PodName]
	coldPod.PodIP = "10.1.39.184"
	coldPod.NotReady = true // even during transient readiness probe failure, stale IP must be replaced
	kc.Pods["cubepod-workloads/"+coldStatus.PodName] = coldPod

	warmPod := kc.Pods["cubepod-workloads/"+warmStatus.PodName]
	warmPod.PodIP = "10.1.39.185"
	kc.Pods["cubepod-workloads/"+warmStatus.PodName] = warmPod

	updated := r.ReconcileRunningPodIPs(ctx)
	if len(updated) != 2 || updated[0] != "box-cold-drift" || updated[1] != "box-warm-drift" {
		t.Fatalf("updated = %v; want [box-cold-drift box-warm-drift]", updated)
	}

	// Verify both in-memory cache and persisted Kubernetes PodBox reflect the new IPs.
	for name, wantIP := range map[string]string{
		"box-cold-drift": "10.1.39.184",
		"box-warm-drift": "10.1.39.185",
	} {
		memSt, ok := r.GetBox(name)
		if !ok || memSt.PodIP != wantIP {
			t.Fatalf("%s in-memory PodIP = %q; want %q", name, memSt.PodIP, wantIP)
		}
		persisted, err := kc.GetPodBox(ctx, "cubepod-workloads", name)
		if err != nil {
			t.Fatalf("GetPodBox(%s): %v", name, err)
		}
		if persisted.Status.PodIP != wantIP {
			t.Fatalf("%s persisted PodIP = %q; want %q", name, persisted.Status.PodIP, wantIP)
		}
	}

	// Second pass with no further drift must be a no-op.
	if again := r.ReconcileRunningPodIPs(ctx); len(again) != 0 {
		t.Fatalf("expected no-op on second pass, got %v", again)
	}
}

func TestSyncPodIP_RealTimeAndGuardrails(t *testing.T) {
	ctx := context.Background()
	kc := controller.NewMemoryKubeClient()
	r := controller.NewReconciler(
		controller.WithKubeClient(kc),
		controller.WithNamespace("cubepod-workloads"),
	)

	status, err := r.Reconcile(ctx, "box-watch-ip", v1alpha1.PodBoxSpec{
		TemplateRef:  "ubuntu:24.04",
		DesiredState: v1alpha1.DesiredStateRunning,
	})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	origIP := status.PodIP

	// Empty PodIP must be ignored (never clobber existing PodIP).
	if r.SyncPodIP(ctx, controller.PodManifest{
		Name:   status.PodName,
		Labels: map[string]string{"pod.cubeplex.ai/box": "box-watch-ip"},
		PodIP:  "",
	}) {
		t.Fatal("expected empty PodIP to be ignored")
	}

	// Mismatched PodName must be ignored.
	if r.SyncPodIP(ctx, controller.PodManifest{
		Name:   "stale-pod-name",
		Labels: map[string]string{"pod.cubeplex.ai/box": "box-watch-ip"},
		PodIP:  "10.1.39.200",
	}) {
		t.Fatal("expected mismatched PodName to be ignored")
	}
	if st, _ := r.GetBox("box-watch-ip"); st.PodIP != origIP {
		t.Fatalf("PodIP changed unexpectedly: got %q, want %q", st.PodIP, origIP)
	}

	// Matching Pod with new IP updates immediately, even when NotReady=true.
	if !r.SyncPodIP(ctx, controller.PodManifest{
		Name:     status.PodName,
		Labels:   map[string]string{"pod.cubeplex.ai/box": "box-watch-ip"},
		PodIP:    "10.1.39.201",
		NotReady: true,
	}) {
		t.Fatal("expected SyncPodIP to return true for drifted PodIP")
	}
	persisted, err := kc.GetPodBox(ctx, "cubepod-workloads", "box-watch-ip")
	if err != nil {
		t.Fatalf("GetPodBox: %v", err)
	}
	if persisted.Status.PodIP != "10.1.39.201" {
		t.Fatalf("persisted PodIP = %q; want 10.1.39.201", persisted.Status.PodIP)
	}
}

func TestReconcile_ReusingPod_RefreshesDriftedPodIP(t *testing.T) {
	ctx := context.Background()
	kc := controller.NewMemoryKubeClient()
	r := controller.NewReconciler(
		controller.WithKubeClient(kc),
		controller.WithNamespace("cubepod-workloads"),
	)

	spec := v1alpha1.PodBoxSpec{
		TemplateRef:  "ubuntu:24.04",
		DesiredState: v1alpha1.DesiredStateRunning,
	}
	st1, err := r.Reconcile(ctx, "box-reuse-drift", spec)
	if err != nil {
		t.Fatalf("initial Reconcile: %v", err)
	}

	// Simulate Pod IP drift in Kubernetes while Pod remains Running.
	pod := kc.Pods["cubepod-workloads/"+st1.PodName]
	pod.PodIP = "10.1.39.222"
	kc.Pods["cubepod-workloads/"+st1.PodName] = pod

	st2, err := r.Reconcile(ctx, "box-reuse-drift", spec)
	if err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}
	if st2.PodIP != "10.1.39.222" {
		t.Fatalf("reused PodIP = %q; want 10.1.39.222", st2.PodIP)
	}
	persisted, err := kc.GetPodBox(ctx, "cubepod-workloads", "box-reuse-drift")
	if err != nil {
		t.Fatalf("GetPodBox: %v", err)
	}
	if persisted.Status.PodIP != "10.1.39.222" {
		t.Fatalf("persisted PodIP = %q; want 10.1.39.222", persisted.Status.PodIP)
	}
}

type failingStatusKubeClient struct {
	*controller.MemoryKubeClient
	failStatusErr error
}

func (f *failingStatusKubeClient) UpdatePodBoxStatus(ctx context.Context, box v1alpha1.PodBox) error {
	if f.failStatusErr != nil {
		return f.failStatusErr
	}
	return f.MemoryKubeClient.UpdatePodBoxStatus(ctx, box)
}

func TestSyncPodIP_DoesNotClobberConcurrentGatewayMutations(t *testing.T) {
	ctx := context.Background()
	kc := controller.NewMemoryKubeClient()
	r := controller.NewReconciler(
		controller.WithKubeClient(kc),
		controller.WithNamespace("cubepod-workloads"),
	)

	// Case A: Gateway concurrently updates Spec (Lifecycle.IdleTimeoutSeconds) and Annotations
	// in Kubernetes before Controller's next SyncFromKube.
	stA, err := r.Reconcile(ctx, "box-concurrent-spec", v1alpha1.PodBoxSpec{
		TemplateRef:  "ubuntu:24.04",
		DesiredState: v1alpha1.DesiredStateRunning,
		Lifecycle:    v1alpha1.LifecyclePolicy{IdleTimeoutSeconds: 300},
	})
	if err != nil {
		t.Fatalf("Reconcile box A: %v", err)
	}
	liveA, err := kc.GetPodBox(ctx, "cubepod-workloads", "box-concurrent-spec")
	if err != nil {
		t.Fatalf("GetPodBox A: %v", err)
	}
	liveA.Spec.Lifecycle.IdleTimeoutSeconds = 3600
	if liveA.Metadata.Annotations == nil {
		liveA.Metadata.Annotations = map[string]string{}
	}
	liveA.Metadata.Annotations["cubepod.io/timeout-seconds"] = "3600"
	if err := kc.UpsertPodBox(ctx, *liveA); err != nil {
		t.Fatalf("Gateway UpsertPodBox A: %v", err)
	}

	if !r.SyncPodIP(ctx, controller.PodManifest{
		Name:   stA.PodName,
		Labels: map[string]string{"pod.cubeplex.ai/box": "box-concurrent-spec"},
		PodIP:  "10.1.39.230",
	}) {
		t.Fatal("expected SyncPodIP to update drifted IP for box A")
	}
	afterA, err := kc.GetPodBox(ctx, "cubepod-workloads", "box-concurrent-spec")
	if err != nil {
		t.Fatalf("GetPodBox A after sync: %v", err)
	}
	if afterA.Status.PodIP != "10.1.39.230" {
		t.Fatalf("box A PodIP = %q; want 10.1.39.230", afterA.Status.PodIP)
	}
	if afterA.Spec.Lifecycle.IdleTimeoutSeconds != 3600 {
		t.Fatalf("box A IdleTimeoutSeconds = %d; want 3600 (must not clobber Gateway Spec)", afterA.Spec.Lifecycle.IdleTimeoutSeconds)
	}
	if afterA.Metadata.Annotations["cubepod.io/timeout-seconds"] != "3600" {
		t.Fatalf("box A annotation clobbered: got %q", afterA.Metadata.Annotations["cubepod.io/timeout-seconds"])
	}

	// Case B: Gateway concurrently pauses the PodBox while Controller still caches Running.
	stB, err := r.Reconcile(ctx, "box-concurrent-pause", v1alpha1.PodBoxSpec{
		TemplateRef:  "ubuntu:24.04",
		DesiredState: v1alpha1.DesiredStateRunning,
	})
	if err != nil {
		t.Fatalf("Reconcile box B: %v", err)
	}
	liveB, err := kc.GetPodBox(ctx, "cubepod-workloads", "box-concurrent-pause")
	if err != nil {
		t.Fatalf("GetPodBox B: %v", err)
	}
	liveB.Spec.DesiredState = v1alpha1.DesiredStatePaused
	liveB.Status.Phase = v1alpha1.PodBoxPhasePaused
	liveB.Status.PodIP = ""
	if err := kc.UpsertPodBox(ctx, *liveB); err != nil {
		t.Fatalf("Gateway pause UpsertPodBox B: %v", err)
	}

	if r.SyncPodIP(ctx, controller.PodManifest{
		Name:   stB.PodName,
		Labels: map[string]string{"pod.cubeplex.ai/box": "box-concurrent-pause"},
		PodIP:  "10.1.39.231",
	}) {
		t.Fatal("expected SyncPodIP to abort when live PodBox is Paused")
	}
	afterB, err := kc.GetPodBox(ctx, "cubepod-workloads", "box-concurrent-pause")
	if err != nil {
		t.Fatalf("GetPodBox B after sync: %v", err)
	}
	if afterB.Status.Phase != v1alpha1.PodBoxPhasePaused || afterB.Spec.DesiredState != v1alpha1.DesiredStatePaused {
		t.Fatalf("box B was resurrected: phase=%q desired=%q", afterB.Status.Phase, afterB.Spec.DesiredState)
	}

	// Case C: Gateway created a new PodBox before Controller's next SyncFromKube tick.
	if err := kc.UpsertPodBox(ctx, v1alpha1.PodBox{
		APIVersion: "cubepod.io/v1alpha1",
		Kind:       "PodBox",
		Metadata:   v1alpha1.ObjectMeta{Name: "box-gw-new", Namespace: "cubepod-workloads"},
		Spec: v1alpha1.PodBoxSpec{
			TemplateRef:  "ubuntu:24.04",
			DesiredState: v1alpha1.DesiredStateRunning,
		},
		Status: v1alpha1.PodBoxStatus{
			Phase:   v1alpha1.PodBoxPhaseRunning,
			PodName: "box-gw-new",
			PodIP:   "10.1.39.10",
		},
	}); err != nil {
		t.Fatalf("UpsertPodBox box-gw-new: %v", err)
	}
	if !r.SyncPodIP(ctx, controller.PodManifest{
		Name:   "box-gw-new",
		Labels: map[string]string{"app.kubernetes.io/name": "cubepod", "pod.cubeplex.ai/box": "box-gw-new"},
		PodIP:  "10.1.39.232",
	}) {
		t.Fatal("expected SyncPodIP to hydrate Gateway-created PodBox and sync drifted IP")
	}
	afterC, err := kc.GetPodBox(ctx, "cubepod-workloads", "box-gw-new")
	if err != nil {
		t.Fatalf("GetPodBox box-gw-new: %v", err)
	}
	if afterC.Status.PodIP != "10.1.39.232" {
		t.Fatalf("box-gw-new PodIP = %q; want 10.1.39.232", afterC.Status.PodIP)
	}
}

func TestSyncPodIP_UpdateFailureLeavesMemoryUntouchedAndRetries(t *testing.T) {
	ctx := context.Background()
	memKube := controller.NewMemoryKubeClient()
	fkc := &failingStatusKubeClient{MemoryKubeClient: memKube}
	r := controller.NewReconciler(
		controller.WithKubeClient(fkc),
		controller.WithNamespace("cubepod-workloads"),
	)

	st, err := r.Reconcile(ctx, "box-retry-ip", v1alpha1.PodBoxSpec{
		TemplateRef:  "ubuntu:24.04",
		DesiredState: v1alpha1.DesiredStateRunning,
	})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	origIP := st.PodIP

	// Simulate Pod IP drift in Kubernetes, and inject a transient status update failure.
	podKey := "cubepod-workloads/" + st.PodName
	pod := memKube.Pods[podKey]
	pod.PodIP = "10.1.39.240"
	memKube.Pods[podKey] = pod
	fkc.failStatusErr = fmt.Errorf("%w: transient conflict", controller.ErrCASConflict)

	if r.SyncPodIP(ctx, pod) {
		t.Fatal("expected SyncPodIP to return false on UpdatePodBoxStatus failure")
	}
	if memSt, _ := r.GetBox("box-retry-ip"); memSt.PodIP != origIP {
		t.Fatalf("in-memory PodIP mutated on error: got %q, want %q", memSt.PodIP, origIP)
	}

	// Clear transient error and verify periodic fallback converges cleanly.
	fkc.failStatusErr = nil
	updated := r.ReconcileRunningPodIPs(ctx)
	if len(updated) != 1 || updated[0] != "box-retry-ip" {
		t.Fatalf("retry updated = %v; want [box-retry-ip]", updated)
	}
	if memSt, _ := r.GetBox("box-retry-ip"); memSt.PodIP != "10.1.39.240" {
		t.Fatalf("in-memory PodIP after retry = %q; want 10.1.39.240", memSt.PodIP)
	}
	persisted, err := memKube.GetPodBox(ctx, "cubepod-workloads", "box-retry-ip")
	if err != nil {
		t.Fatalf("GetPodBox after retry: %v", err)
	}
	if persisted.Status.PodIP != "10.1.39.240" {
		t.Fatalf("persisted PodIP after retry = %q; want 10.1.39.240", persisted.Status.PodIP)
	}
}

func TestBuildSandboxPodInjectsEgressLocalForwards(t *testing.T) {
	tpl := v1alpha1.PodTemplateSpec{
		RuntimeClassName: "kata-qemu",
		Image:            "ubuntu:24.04",
		Storage: v1alpha1.StorageSpec{
			StorageClassName: "lvm",
			RootfsSize:       "10Gi",
			WorkspaceSize:    "10Gi",
		},
		Egress: v1alpha1.EgressConfig{
			Enabled:     true,
			ExchangeURL: "https://backend.svc:8443/api/v1/internal/egress/exchange",
			LocalForwards: []v1alpha1.LocalForwardSpec{
				{
					Listen:         "127.0.0.1:8319",
					TargetPath:     "/api/v1/internal/context/dispatch",
					ForwardHeaders: []string{"x-codemode-command-id", "x-codemode-nonce"},
				},
			},
		},
	}
	pod := controller.BuildPodManifest("sbx-fwd", tpl, v1alpha1.PodBoxSpec{}, v1alpha1.PodBoxStatus{}, controller.PodBuildOptions{})
	if len(pod.Containers) < 2 || pod.Containers[1].Name != "egress" {
		t.Fatalf("expected egress sidecar container, got %+v", pod.Containers)
	}
	raw, ok := envValue(pod.Containers[1].Env, "CUBEPOD_EGRESS_LOCAL_FORWARDS")
	if !ok || !strings.Contains(raw, `"listen":"127.0.0.1:8319"`) || !strings.Contains(raw, `"targetPath":"/api/v1/internal/context/dispatch"`) {
		t.Fatalf("unexpected CUBEPOD_EGRESS_LOCAL_FORWARDS: %q (ok=%v)", raw, ok)
	}
}
