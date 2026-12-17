// Copyright 2026 Google Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/containerd/nri/pkg/api"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	podresources "k8s.io/kubelet/pkg/apis/podresources/v1alpha1"
)

// Tests for binding annotated device injection to kubelet GPU allocations.

// allCharDevices: every path exists as a char device, so only the allocation check can reject.
func allCharDevices(path string, st *unix.Stat_t) error {
	if path == "/dev/nvidia-caps" {
		*st = unix.Stat_t{Mode: unix.S_IFDIR | 0o755}
		return nil
	}
	*st = unix.Stat_t{Mode: unix.S_IFCHR | 0o666, Rdev: unix.Mkdev(195, 0)}
	return nil
}

// writeCaps lays out /proc/driver/nvidia/capabilities the way the driver does.
func writeCaps(t *testing.T, minors map[string]int) string {
	t.Helper()
	dir := t.TempDir()
	for file, minor := range minors {
		path := filepath.Join(dir, file)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("os.MkdirAll(%q) failed: %v", filepath.Dir(path), err)
		}
		if err := os.WriteFile(path, []byte(fmt.Sprintf("DeviceFileMinor: %d\nDeviceFileMode: 292\nDeviceFileModify: 1\n", minor)), 0o644); err != nil {
			t.Fatalf("os.WriteFile(%q) failed: %v", path, err)
		}
	}
	return dir
}

func annotation(paths ...string) string {
	var b strings.Builder
	for _, p := range paths {
		b.WriteString("- path: " + p + "\n")
	}
	return b.String()
}

func TestAllocationBinding(t *testing.T) {
	noMIG := writeCaps(t, map[string]int{"mig/config": 1, "mig/monitor": 2})
	// Two GPU instances on GPU 0, as on a MIG-partitioned node shared by two pods.
	migNode := writeCaps(t, map[string]int{
		"mig/config": 1, "mig/monitor": 2,
		"gpu0/mig/gi0/access": 21, "gpu0/mig/gi0/ci0/access": 22,
		"gpu0/mig/gi1/access": 30, "gpu0/mig/gi1/ci0/access": 31,
	})
	// Fractional G4: one host-managed instance on GPU 0.
	fractional := writeCaps(t, map[string]int{
		"mig/config": 1, "mig/monitor": 2,
		"gpu0/mig/gi0/access": 3, "gpu0/mig/gi0/ci0/access": 4,
	})
	allEight := []string{"nvidia0", "nvidia1", "nvidia2", "nvidia3", "nvidia4", "nvidia5", "nvidia6", "nvidia7"}
	gpuDirect := []string{"/dev/nvidia0", "/dev/nvidia1", "/dev/nvidia2", "/dev/nvidia3", "/dev/nvidia4", "/dev/nvidia5", "/dev/nvidia6", "/dev/nvidia7", "/dev/nvidiactl", "/dev/nvidia-uvm", "/dev/dmabuf_import_helper"}

	tests := []struct {
		name      string
		allocated []string
		lookupErr error
		capsDir   string
		request   []string
		want      []string
		wantErr   bool
	}{
		{name: "gpudirect_sidecar_of_pod_holding_all_8_gpus", allocated: allEight, capsDir: noMIG, request: gpuDirect},
		{name: "pod_without_gpu_cannot_get_gpu_node", capsDir: noMIG, request: []string{"/dev/nvidia0"}, wantErr: true},
		{name: "pod_without_gpu_cannot_get_nvidiactl", capsDir: noMIG, request: []string{"/dev/nvidiactl"}, wantErr: true},
		{name: "pod_without_gpu_cannot_get_nvidia_uvm", capsDir: noMIG, request: []string{"/dev/nvidia-uvm"}, wantErr: true},
		{name: "pod_without_gpu_cannot_get_dmabuf_helper", capsDir: noMIG, request: []string{"/dev/dmabuf_import_helper"}, wantErr: true},
		{name: "pod_without_gpu_cannot_get_mig_cap", capsDir: fractional, request: []string{"/dev/nvidia-caps/nvidia-cap3"}, wantErr: true},
		{name: "pod_without_gpu_cannot_get_mig_config", capsDir: fractional, request: []string{"/dev/nvidia-caps/nvidia-cap1"}, wantErr: true},
		{name: "pod_holding_gpu0_skips_unallocated_gpu1", allocated: []string{"nvidia0"}, capsDir: noMIG, request: []string{"/dev/nvidia0", "/dev/nvidia1"}, want: []string{"/dev/nvidia0"}},
		{name: "pod_holding_gpu1_skips_unallocated_gpu10", allocated: []string{"nvidia1"}, capsDir: noMIG, request: []string{"/dev/nvidia10"}, want: []string{}},
		{name: "partial_gpu_tcpxo_annotation_injects_only_allocated_gpus", allocated: []string{"nvidia0", "nvidia1"}, capsDir: noMIG, request: gpuDirect, want: []string{"/dev/nvidia0", "/dev/nvidia1", "/dev/nvidiactl", "/dev/nvidia-uvm", "/dev/dmabuf_import_helper"}},
		{name: "pod_holding_gpu0_gets_gpu0_and_shared_nodes", allocated: []string{"nvidia0"}, capsDir: noMIG, request: []string{"/dev/nvidia0", "/dev/nvidiactl", "/dev/nvidia-uvm"}},
		{name: "time_shared_gpu_maps_to_physical_gpu", allocated: []string{"nvidia0/vgpu3"}, capsDir: noMIG, request: []string{"/dev/nvidia0"}},
		{name: "time_shared_gpu_skips_other_gpu", allocated: []string{"nvidia0/vgpu3"}, capsDir: noMIG, request: []string{"/dev/nvidia3"}, want: []string{}},
		{name: "mig_pod_gets_its_own_instance_nodes", allocated: []string{"nvidia0/gi1"}, capsDir: migNode, request: []string{"/dev/nvidia0", "/dev/nvidia-caps/nvidia-cap30", "/dev/nvidia-caps/nvidia-cap31"}},
		{name: "mig_pod_cannot_get_other_tenants_instance", allocated: []string{"nvidia0/gi1"}, capsDir: migNode, request: []string{"/dev/nvidia-caps/nvidia-cap21"}, wantErr: true},
		{name: "mig_pod_cannot_get_other_tenants_compute_instance", allocated: []string{"nvidia0/gi1"}, capsDir: migNode, request: []string{"/dev/nvidia-caps/nvidia-cap22"}, wantErr: true},
		{name: "mig_pod_cannot_get_unknown_mig_cap", allocated: []string{"nvidia0/gi1"}, capsDir: migNode, request: []string{"/dev/nvidia-caps/nvidia-cap99"}, wantErr: true},
		{name: "mig_pod_skips_mig_config", allocated: []string{"nvidia0/gi1"}, capsDir: migNode, request: []string{"/dev/nvidia-caps/nvidia-cap1"}, want: []string{}},
		{name: "mig_pod_skips_mig_monitor", allocated: []string{"nvidia0/gi1"}, capsDir: migNode, request: []string{"/dev/nvidia-caps/nvidia-cap2"}, want: []string{}},
		{name: "shared_mig_instance_maps_to_instance", allocated: []string{"nvidia0/gi0/vgpu1"}, capsDir: migNode, request: []string{"/dev/nvidia-caps/nvidia-cap21", "/dev/nvidia-caps/nvidia-cap22"}},
		{name: "fractional_g4_pod_gets_instance_nodes", allocated: []string{"nvidia0"}, capsDir: fractional, request: []string{"/dev/nvidia-caps/nvidia-cap3", "/dev/nvidia-caps/nvidia-cap4"}},
		{name: "fractional_g4_pod_skips_mig_config", allocated: []string{"nvidia0"}, capsDir: fractional, request: []string{"/dev/nvidia-caps/nvidia-cap1"}, want: []string{}},
		{name: "documented_cap1_to_cap4_annotation_injects_only_cap3_and_cap4", allocated: []string{"nvidia0"}, capsDir: fractional, request: []string{"/dev/nvidia-caps/nvidia-cap1", "/dev/nvidia-caps/nvidia-cap2", "/dev/nvidia-caps/nvidia-cap3", "/dev/nvidia-caps/nvidia-cap4"}, want: []string{"/dev/nvidia-caps/nvidia-cap3", "/dev/nvidia-caps/nvidia-cap4"}},
		{name: "kubelet_lookup_failure_fails_closed", allocated: []string{"nvidia0"}, lookupErr: errors.New("connection refused"), capsDir: noMIG, request: []string{"/dev/nvidia0"}, wantErr: true},
		{name: "unrecognized_device_id_fails_closed", allocated: []string{"GPU-4cf8db2d"}, capsDir: noMIG, request: []string{"/dev/nvidia0"}, wantErr: true},
		{name: "device_id_with_unknown_prefix_fails_closed", allocated: []string{"other-nvidia0"}, capsDir: noMIG, request: []string{"/dev/nvidia0"}, wantErr: true},
		{name: "device_id_with_unknown_suffix_fails_closed", allocated: []string{"nvidia0/unknown"}, capsDir: noMIG, request: []string{"/dev/nvidia0"}, wantErr: true},
		{name: "missing_capability_file_fails_closed", allocated: []string{"nvidia0/gi7"}, capsDir: migNode, request: []string{"/dev/nvidia0"}, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := &plugin{
				lstat: allCharDevices,
				allocations: func(_ context.Context, ns, name string) ([]string, error) {
					if ns != "tenant-a" || name != "pod-a" {
						t.Errorf("allocations(%q, %q) called, want (tenant-a, pod-a)", ns, name)
					}
					return tc.allocated, tc.lookupErr
				},
				capabilitiesDir: tc.capsDir,
			}
			pod := &api.PodSandbox{Name: "pod-a", Namespace: "tenant-a", Annotations: map[string]string{"devices.gke.io/container.sidecar": annotation(tc.request...)}}
			adj, _, err := p.CreateContainer(t.Context(), pod, &api.Container{Name: "sidecar"})
			if (err != nil) != tc.wantErr {
				t.Fatalf("CreateContainer() with allocation %v requesting %v: error = %v, wantErr %v", tc.allocated, tc.request, err, tc.wantErr)
			}
			if tc.wantErr {
				if adj != nil {
					t.Errorf("CreateContainer() adjustment on error = %v, want nil", adj)
				}
				return
			}
			var got []string
			for _, d := range adj.GetLinux().GetDevices() {
				got = append(got, d.GetPath())
			}
			wantSrc := tc.want
			if wantSrc == nil {
				wantSrc = tc.request
			}
			want := append([]string(nil), wantSrc...)
			sort.Strings(got)
			sort.Strings(want)
			if strings.Join(got, ",") != strings.Join(want, ",") {
				t.Errorf("CreateContainer() injected %v, want %v", got, want)
			}
		})
	}
}

func TestUnannotatedContainerDoesNotQueryKubelet(t *testing.T) {
	p := &plugin{
		lstat: allCharDevices,
		allocations: func(context.Context, string, string) ([]string, error) {
			t.Error("allocations called for a container without a device annotation")
			return nil, nil
		},
	}
	pod := &api.PodSandbox{Name: "kube-dns", Namespace: "kube-system", Annotations: map[string]string{"devices.gke.io/container.other": "- path: /dev/nvidia0\n"}}
	if _, _, err := p.CreateContainer(t.Context(), pod, &api.Container{Name: "kubedns"}); err != nil {
		t.Errorf("CreateContainer() for unannotated container failed: %v", err)
	}
}

func TestNilAllocationListerFailsClosed(t *testing.T) {
	p := &plugin{lstat: allCharDevices}
	pod := &api.PodSandbox{Name: "pod-a", Namespace: "tenant-a", Annotations: map[string]string{"devices.gke.io/container.c": "- path: /dev/nvidia0\n"}}
	if adj, _, err := p.CreateContainer(t.Context(), pod, &api.Container{Name: "c"}); err == nil {
		t.Errorf("CreateContainer() without an allocation lister = %v, want error", adj)
	}
}

func TestCreateContainerEdgeCases(t *testing.T) {
	p := &plugin{
		lstat: func(string, *unix.Stat_t) error { return unix.ENOENT },
		allocations: func(context.Context, string, string) ([]string, error) {
			return []string{"nvidia0"}, nil
		},
	}
	if adj, updates, err := p.CreateContainer(t.Context(), nil, &api.Container{Name: "app"}); err != nil || adj != nil || len(updates) != 0 {
		t.Errorf("CreateContainer(nil pod) = (%v, %v, %v), want (nil, nil, nil)", adj, updates, err)
	}
	if adj, updates, err := p.CreateContainer(t.Context(), &api.PodSandbox{Name: "pod-a", Namespace: "tenant-a"}, nil); err != nil || adj != nil || len(updates) != 0 {
		t.Errorf("CreateContainer(nil container) = (%v, %v, %v), want (nil, nil, nil)", adj, updates, err)
	}
	pod := &api.PodSandbox{Name: "pod-a", Namespace: "tenant-a", Annotations: map[string]string{"devices.gke.io/container.app": "- path: /dev/nvidiactl\n"}}
	if adj, _, err := p.CreateContainer(t.Context(), pod, &api.Container{Name: "app"}); err == nil || adj != nil {
		t.Errorf("CreateContainer() with missing host device = (%v, %v), want (nil, error)", adj, err)
	}
}

// fakeKubelet serves the v1alpha1 PodResources API the way the kubelet does.
type fakeKubelet struct {
	podresources.UnimplementedPodResourcesListerServer
	resp *podresources.ListPodResourcesResponse
}

func (f *fakeKubelet) List(context.Context, *podresources.ListPodResourcesRequest) (*podresources.ListPodResourcesResponse, error) {
	return f.resp, nil
}

func TestKubeletGPUAllocationsOverUnixSocket(t *testing.T) {
	dir, err := os.MkdirTemp("", "podres")
	if err != nil {
		t.Fatalf("os.MkdirTemp failed: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "kubelet.sock")
	lis, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatalf("net.Listen(unix, %q) failed: %v", socket, err)
	}
	srv := grpc.NewServer()
	podresources.RegisterPodResourcesListerServer(srv, &fakeKubelet{resp: &podresources.ListPodResourcesResponse{PodResources: []*podresources.PodResources{
		{Name: "trainer", Namespace: "tenant-a", Containers: []*podresources.ContainerResources{
			{Name: "tcpxo-daemon"},
			{Name: "nccl-test", Devices: []*podresources.ContainerDevices{
				{ResourceName: "nvidia.com/gpu", DeviceIds: []string{"nvidia0", "nvidia1"}},
				{ResourceName: "networking.gke.io.networks/vpc1", DeviceIds: []string{"eth1"}},
			}},
		}},
		{Name: "trainer", Namespace: "tenant-b", Containers: []*podresources.ContainerResources{
			{Name: "main", Devices: []*podresources.ContainerDevices{{ResourceName: "nvidia.com/gpu", DeviceIds: []string{"nvidia2"}}}},
		}},
		{Name: "web", Namespace: "tenant-a", Containers: []*podresources.ContainerResources{{Name: "nginx"}}},
		{Name: "dup-pod", Namespace: "tenant-a", Containers: []*podresources.ContainerResources{
			{Name: "main", Devices: []*podresources.ContainerDevices{{ResourceName: "nvidia.com/gpu", DeviceIds: []string{"nvidia0"}}}},
		}},
		{Name: "dup-pod", Namespace: "tenant-a", Containers: []*podresources.ContainerResources{
			{Name: "main", Devices: []*podresources.ContainerDevices{{ResourceName: "nvidia.com/gpu", DeviceIds: []string{"nvidia1"}}}},
		}},
	}}})
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)

	list := kubeletGPUAllocations(socket)
	for _, tc := range []struct {
		ns, name string
		want     string
		wantErr  bool
	}{
		{ns: "tenant-a", name: "trainer", want: "nvidia0,nvidia1"},
		{ns: "tenant-b", name: "trainer", want: "nvidia2"},
		{ns: "tenant-a", name: "web", want: ""},
		{ns: "tenant-c", name: "trainer", wantErr: true},
		{ns: "tenant-a", name: "dup-pod", wantErr: true},
	} {
		got, err := list(t.Context(), tc.ns, tc.name)
		if (err != nil) != tc.wantErr {
			t.Errorf("allocations(%q, %q) error = %v, wantErr %v", tc.ns, tc.name, err, tc.wantErr)
			continue
		}
		if strings.Join(got, ",") != tc.want {
			t.Errorf("allocations(%q, %q) = %v, want %s", tc.ns, tc.name, got, tc.want)
		}
	}

	if _, err := kubeletGPUAllocations(filepath.Join(dir, "missing.sock"))(t.Context(), "tenant-a", "trainer"); err == nil {
		t.Error("allocations() against a missing socket succeeded, want error")
	}
}
