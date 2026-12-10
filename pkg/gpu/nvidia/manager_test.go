// Copyright 2017 Google Inc. All Rights Reserved.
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

package nvidia

import (
	"fmt"
	"io/ioutil"
	"os"
	"path"
	"reflect"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/container-engine-accelerators/pkg/gpu/nvidia/nvmlutil"
	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/google/go-cmp/cmp"
	pluginapi "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"
)

func TestGPUConfig_AddDefaultsAndValidate(t *testing.T) {
	type fields struct {
		GPUPartitionSize           string
		MaxTimeSharedClientsPerGPU int
		GPUSharingConfig           GPUSharingConfig
	}
	tests := []struct {
		name       string
		fields     fields
		wantErr    bool
		wantFields fields
	}{
		{
			name:       "valid config, no sharing",
			fields:     fields{},
			wantErr:    false,
			wantFields: fields{},
		},
		{
			name:    "valid config, time-sharing",
			fields:  fields{MaxTimeSharedClientsPerGPU: 10},
			wantErr: false,
			wantFields: fields{
				MaxTimeSharedClientsPerGPU: 10,
				GPUSharingConfig: GPUSharingConfig{
					GPUSharingStrategy:     "time-sharing",
					MaxSharedClientsPerGPU: 10,
				},
			},
		},
		{
			name: "invalid sharing strategy",
			fields: fields{
				GPUSharingConfig: GPUSharingConfig{
					GPUSharingStrategy:     "invalid",
					MaxSharedClientsPerGPU: 10,
				},
			},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := &GPUConfig{
				GPUPartitionSize:           tt.fields.GPUPartitionSize,
				MaxTimeSharedClientsPerGPU: tt.fields.MaxTimeSharedClientsPerGPU,
				GPUSharingConfig:           tt.fields.GPUSharingConfig,
			}
			if err := config.AddDefaultsAndValidate(); (err != nil) != tt.wantErr {
				t.Errorf("GPUConfig.AddDefaultsAndValidate() error = %v, wantErr %v", err, tt.wantErr)
			}
			wantConfig := &GPUConfig{
				GPUPartitionSize:           tt.wantFields.GPUPartitionSize,
				MaxTimeSharedClientsPerGPU: tt.wantFields.MaxTimeSharedClientsPerGPU,
				GPUSharingConfig:           tt.wantFields.GPUSharingConfig,
			}
			if !tt.wantErr && !reflect.DeepEqual(config, wantConfig) {
				t.Errorf("GPUConfig was not defaulted correctly, got = %v, want = %v", config, wantConfig)
			}
		})
	}
}

func TestGPUConfig_AddHealthCriticalXid(t *testing.T) {
	type fields struct {
		XID_CONFIG        string
		HealthCriticalXid []int
	}
	tests := []struct {
		name     string
		fields   fields
		wantErr  bool
		wantXids fields
	}{
		{
			name:     "valid config, no HealthCriticalXid",
			fields:   fields{},
			wantErr:  false,
			wantXids: fields{},
		},
		{
			name:    "valid config, HealthCriticalXid",
			fields:  fields{XID_CONFIG: "61, 31"},
			wantErr: false,
			wantXids: fields{
				HealthCriticalXid: []int{61, 31},
			},
		},
		{
			name:    "valid config with empty space HealthCriticalXid",
			fields:  fields{XID_CONFIG: "31,  32,34"},
			wantErr: false,
			wantXids: fields{
				HealthCriticalXid: []int{31, 32, 34},
			},
		},
		{
			name:    "invalid config, HealthCriticalXid",
			fields:  fields{XID_CONFIG: "31,32,x"},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := &GPUConfig{}
			os.Setenv("XID_CONFIG", tt.fields.XID_CONFIG)
			if err := config.AddHealthCriticalXid(); (err != nil) != tt.wantErr {
				t.Errorf("GPUConfig.AddHealthCriticalXid() error = %v, wantErr %v", err, tt.wantErr)
			}
			wantConfig := &GPUConfig{
				HealthCriticalXid: tt.wantXids.HealthCriticalXid,
			}
			if !tt.wantErr && !reflect.DeepEqual(config, wantConfig) {
				t.Errorf("GPUConfig was not defaulted correctly, got = %v, want = %v", config, wantConfig)
			}
			os.Unsetenv("XID_CONFIG")
		})
	}
}

func Test_nvidiaGPUManager_Envs(t *testing.T) {
	tests := []struct {
		name                string
		totalMemPerGPU      uint64
		gpuConfig           GPUConfig
		numDevicesRequested int
		want                map[string]string
	}{
		{
			name:                "No GPU sharing enabled",
			totalMemPerGPU:      80 * 1024,
			gpuConfig:           GPUConfig{},
			numDevicesRequested: 1,
			want:                map[string]string{},
		},
		{
			name:           "time-sharing enabled",
			totalMemPerGPU: 80 * 1024,
			gpuConfig: GPUConfig{
				GPUSharingConfig: GPUSharingConfig{
					GPUSharingStrategy:     "time-sharing",
					MaxSharedClientsPerGPU: 10,
				},
			},
			numDevicesRequested: 1,
			want:                map[string]string{},
		},
		{
			name: "MPS enabled, single GPU request",
			// totalMemPerGPU is 80G.
			totalMemPerGPU: 80 * 1024 * 1024 * 1024,
			gpuConfig: GPUConfig{
				GPUSharingConfig: GPUSharingConfig{
					GPUSharingStrategy:     "mps",
					MaxSharedClientsPerGPU: 10,
				},
			},
			numDevicesRequested: 1,
			want: map[string]string{
				mpsThreadLimitEnv: "10",
				mpsMemLimitEnv:    "0=8192M",
			},
		},
		{
			name: "MPS enabled, multiple GPU request",
			// totalMemPerGPU is 80G.
			totalMemPerGPU: 80 * 1024 * 1024 * 1024,
			gpuConfig: GPUConfig{
				GPUSharingConfig: GPUSharingConfig{
					GPUSharingStrategy:     "mps",
					MaxSharedClientsPerGPU: 10,
				},
			},
			numDevicesRequested: 5,
			want: map[string]string{
				mpsThreadLimitEnv: "50",
				mpsMemLimitEnv:    "0=40960M",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ngm := &nvidiaGPUManager{
				gpuConfig:      tt.gpuConfig,
				totalMemPerGPU: tt.totalMemPerGPU,
			}
			if got := ngm.Envs(tt.numDevicesRequested); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("nvidiaGPUManager.Envs() = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_topology(t *testing.T) {
	testDevDir, err := ioutil.TempDir("", "pci")
	defer os.RemoveAll(testDevDir)
	if err != nil {
		t.Errorf("unable to create %q temp dir for testing...", testDevDir)
	}
	device := nvml.Device{}

	testCases := []struct {
		name             string
		pciDevicesRoot   string
		busID            [32]int8
		numaFileContent  string
		numaFileDir      string
		wantTopologyInfo *pluginapi.TopologyInfo
		wantError        bool
	}{
		{
			name:           "valid numa configuration and topology info",
			pciDevicesRoot: testDevDir,
			busID: [32]int8{'0', '0', '0', '0', '0', '0', '0', '0', ':', '3', 'b', ':', '0', '0', '.', '0', 0, // null terminator
				0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0},
			numaFileContent: "0",
			numaFileDir:     "0000:3b:00.0",
			wantTopologyInfo: &pluginapi.TopologyInfo{
				Nodes: []*pluginapi.NUMANode{
					{
						ID: 0,
					},
				},
			},
			wantError: false,
		},
		{
			name:           "invalid valid numa configuration",
			pciDevicesRoot: testDevDir,
			busID: [32]int8{'0', ':', '3', 'b', ':', '0', '0', '.', '0', 0, // null terminator
				0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0},
			numaFileContent:  "0",
			numaFileDir:      "0000:3b:00.0",
			wantTopologyInfo: nil,
			wantError:        true,
		},
		{
			name:           "no numa configuration",
			pciDevicesRoot: testDevDir,
			busID: [32]int8{'0', '0', '0', '0', '0', '0', '0', '0', ':', '3', 'b', ':', '0', '0', '.', '0', 0, // null terminator
				0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0},
			numaFileContent:  "-1",
			numaFileDir:      "0000:3b:00.0",
			wantTopologyInfo: nil,
			wantError:        true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// overriding nvmlutil.NvmlDeviceInfo to nvmlutil.MockDeviceInfo interface
			nvmlutil.NvmlDeviceInfo = &nvmlutil.MockDeviceInfo{}
			pciDevicesRoot = testDevDir
			mockInfo := nvmlutil.NvmlDeviceInfo.(*nvmlutil.MockDeviceInfo)
			mockInfo.BusID = tc.busID
			if len(tc.numaFileContent) > 0 {
				err = os.MkdirAll(path.Join(testDevDir, tc.numaFileDir), 0755)
				if err != nil {
					t.Errorf("unable to create %q directory in %q", tc.numaFileDir, testDevDir)
				}
				fileName := path.Join(testDevDir, "0000:3b:00.0", "numa_node")
				file, err := os.Create(fileName)
				if err != nil {
					t.Errorf("unable to create %q file", fileName)
				}
				err = ioutil.WriteFile(file.Name(), []byte(tc.numaFileContent), 0644)
				if err != nil {
					t.Errorf("unable to write following content to %q file: %q", fileName, tc.numaFileContent)
				}
			}
			gotTopologyInfo, gotError := nvmlutil.Topology(device, tc.pciDevicesRoot)
			if gotError != nil && !tc.wantError {
				t.Errorf("%v", gotError)
			}
			if diff := cmp.Diff(tc.wantTopologyInfo, gotTopologyInfo); diff != "" {
				t.Errorf("unexpected topologyInfo (-want, +got) = %s", diff)
			}

		})
	}
}

func setupVGPUFixture(t *testing.T) (string, string) {
	t.Helper()
	devDir := t.TempDir()
	procDir := t.TempDir()

	if err := os.MkdirAll(path.Join(procDir, "driver/nvidia/capabilities/gpu0/mig/gi0/ci0"), 0755); err != nil {
		t.Fatalf("failed to create capabilities dir: %v", err)
	}
	if err := os.MkdirAll(path.Join(devDir, "nvidia-caps"), 0755); err != nil {
		t.Fatalf("failed to create nvidia-caps dir: %v", err)
	}

	for file, minor := range map[string]int{
		"driver/nvidia/capabilities/gpu0/mig/gi0/access":     12,
		"driver/nvidia/capabilities/gpu0/mig/gi0/ci0/access": 13,
	} {
		content := fmt.Sprintf("DeviceFileMinor: %d\nDeviceFileMode: 292", minor)
		if err := os.WriteFile(path.Join(procDir, file), []byte(content), 0644); err != nil {
			t.Fatalf("failed to write %q: %v", file, err)
		}
	}

	for _, dev := range []string{
		nvidiaCtlDevice,
		nvidiaUVMDevice,
		nvidiaUVMToolsDevice,
		nvidiaModesetDevice,
		"nvidia0",
		"nvidia-caps/nvidia-cap12",
		"nvidia-caps/nvidia-cap13",
	} {
		if err := os.WriteFile(path.Join(devDir, dev), nil, 0644); err != nil {
			t.Fatalf("failed to create device node %q: %v", dev, err)
		}
	}

	origNvmlDeviceInfo := nvmlutil.NvmlDeviceInfo
	nvmlutil.NvmlDeviceInfo = &nvmlutil.MockDeviceInfo{TestDevDir: devDir}
	t.Cleanup(func() {
		nvmlutil.NvmlDeviceInfo = origNvmlDeviceInfo
	})

	return devDir, procDir
}

func TestNvidiaGPUManagerDeviceSpecVGPU(t *testing.T) {
	devDir, procDir := setupVGPUFixture(t)

	nvidia0Spec := pluginapi.DeviceSpec{
		HostPath:      path.Join(devDir, "nvidia0"),
		ContainerPath: path.Join(devDir, "nvidia0"),
		Permissions:   "mrw",
	}
	vgpuSpecs := []pluginapi.DeviceSpec{
		nvidia0Spec,
		{
			HostPath:      path.Join(devDir, "nvidia-caps/nvidia-cap12"),
			ContainerPath: path.Join(devDir, "nvidia-caps/nvidia-cap12"),
			Permissions:   "mrw",
		},
		{
			HostPath:      path.Join(devDir, "nvidia-caps/nvidia-cap13"),
			ContainerPath: path.Join(devDir, "nvidia-caps/nvidia-cap13"),
			Permissions:   "mrw",
		},
	}

	tests := []struct {
		name      string
		gpuConfig GPUConfig
		deviceID  string
		wantSpecs []pluginapi.DeviceSpec
	}{
		{
			name:      "vgpu",
			gpuConfig: GPUConfig{GPUFractionDivisor: 8},
			deviceID:  "nvidia0",
			wantSpecs: vgpuSpecs,
		},
		{
			name: "vgpu_time_sharing",
			gpuConfig: GPUConfig{
				GPUFractionDivisor: 4,
				GPUSharingConfig: GPUSharingConfig{
					GPUSharingStrategy:     "time-sharing",
					MaxSharedClientsPerGPU: 2,
				},
			},
			deviceID:  "nvidia0/vgpu0",
			wantSpecs: vgpuSpecs,
		},
		{
			name:      "non_vgpu",
			gpuConfig: GPUConfig{GPUFractionDivisor: 1},
			deviceID:  "nvidia0",
			wantSpecs: []pluginapi.DeviceSpec{nvidia0Spec},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ngm := NewNvidiaGPUManager(devDir, procDir, nil, tc.gpuConfig)
			if err := ngm.Start(); err != nil {
				t.Fatalf("ngm.Start() failed: %v", err)
			}

			gotPhys := ngm.ListPhysicalDevices()
			wantPhys := map[string]pluginapi.Device{
				"nvidia0": {ID: "nvidia0", Health: pluginapi.Healthy},
			}
			if diff := cmp.Diff(wantPhys, gotPhys); diff != "" {
				t.Errorf("ngm.ListPhysicalDevices() diff (-want +got):\n%s", diff)
			}

			gotSpecs, err := ngm.DeviceSpec(tc.deviceID)
			if err != nil {
				t.Fatalf("ngm.DeviceSpec(%q) failed: %v", tc.deviceID, err)
			}
			if diff := cmp.Diff(tc.wantSpecs, gotSpecs); diff != "" {
				t.Errorf("ngm.DeviceSpec(%q) diff (-want +got):\n%s", tc.deviceID, diff)
			}
		})
	}
}

func TestNvidiaGPUManagerDeviceSpecUnhealthyVGPU(t *testing.T) {
	devDir, procDir := setupVGPUFixture(t)
	ngm := NewNvidiaGPUManager(devDir, procDir, nil, GPUConfig{GPUFractionDivisor: 2})
	if err := ngm.Start(); err != nil {
		t.Fatalf("ngm.Start() failed: %v", err)
	}
	ngm.SetUnhealthy("nvidia0", string(HealthReasonXID))

	if got, err := ngm.DeviceSpec("nvidia0"); err == nil {
		t.Errorf("ngm.DeviceSpec(%q) = (%v, nil), want non-nil error", "nvidia0", got)
	}
}

func TestListPhysicalGPUsAndHealthAcrossModes(t *testing.T) {
	topo0 := &pluginapi.TopologyInfo{Nodes: []*pluginapi.NUMANode{{ID: 0}}}
	topo1 := &pluginapi.TopologyInfo{Nodes: []*pluginapi.NUMANode{{ID: 1}}}

	devDir := t.TempDir()
	procDir := t.TempDir()
	ngm := NewNvidiaGPUManager(devDir, procDir, nil, GPUConfig{
		GPUPartitionSize: "3g.20gb",
		GPUSharingConfig: GPUSharingConfig{
			GPUSharingStrategy:     "time-sharing",
			MaxSharedClientsPerGPU: 2,
		},
	})
	ngm.registerDevice("nvidia0", topo0)
	ngm.registerDevice("nvidia1", topo1)
	ngm.registerDevice("nvidia0/gi1", topo0)
	ngm.registerDevice("nvidia0/gi2", topo0)
	ngm.registerDevice("nvidia1/gi1", topo1)
	ngm.registerDevice("nvidia1/gi2", topo1)

	// ListPhysicalDevices returns the partition map on MIG nodes, whereas
	// ListPhysicalGPUs and PhysicalGPUIDs return the physical GPUs (nvidia0, nvidia1).
	if got := ngm.PhysicalGPUIDs(); !reflect.DeepEqual(got, []string{"nvidia0", "nvidia1"}) {
		t.Errorf("PhysicalGPUIDs() = %v, want [nvidia0 nvidia1]", got)
	}
	physGPUs := ngm.ListPhysicalGPUs()
	if _, ok := physGPUs["nvidia0"]; !ok {
		t.Error("ListPhysicalGPUs() missing nvidia0")
	}
	if _, ok := physGPUs["nvidia0/gi1"]; ok {
		t.Error("ListPhysicalGPUs() must not contain MIG partitions")
	}

	// Setting health via virtual device ID (nvidia0/gi1/vgpu0) updates the
	// backing MIG partition (nvidia0/gi1) and preserves its Topology.
	ngm.SetUnhealthy("nvidia0/gi1/vgpu0", string(HealthReasonGPUReset))
	if got := ngm.DeviceHealth("nvidia0/gi1"); got != pluginapi.Unhealthy {
		t.Errorf("DeviceHealth(nvidia0/gi1) = %q, want %q", got, pluginapi.Unhealthy)
	}
	if got := ngm.DeviceHealth("nvidia0/gi1/vgpu1"); got != pluginapi.Unhealthy {
		t.Errorf("DeviceHealth(nvidia0/gi1/vgpu1) = %q, want %q", got, pluginapi.Unhealthy)
	}
	allDevs := ngm.ListDevices()
	if dev := allDevs["nvidia0/gi1/vgpu0"]; dev.Health != pluginapi.Unhealthy || !reflect.DeepEqual(dev.Topology, topo0) {
		t.Errorf("ListDevices()[nvidia0/gi1/vgpu0] = %+v, want Unhealthy with preserved topology", dev)
	}
	if dev := allDevs["nvidia0/gi2/vgpu0"]; dev.Health != pluginapi.Healthy {
		t.Errorf("ListDevices()[nvidia0/gi2/vgpu0].Health = %q, want Healthy", dev.Health)
	}

	// Setting health via non-MIG virtual device ID (nvidia0/vgpu0) updates
	// physical GPU nvidia0 and preserves its Topology.
	ngm.SetUnhealthy("nvidia0/vgpu0", string(HealthReasonGPUReset))
	if got := ngm.DeviceHealth("nvidia0"); got != pluginapi.Unhealthy {
		t.Errorf("DeviceHealth(nvidia0) = %q, want %q", got, pluginapi.Unhealthy)
	}
	if got := ngm.ListPhysicalGPUs()["nvidia0"].Topology; !reflect.DeepEqual(got, topo0) {
		t.Errorf("nvidia0 topology = %+v, want %+v", got, topo0)
	}
}

func TestDeviceSpecConcurrentWithHealthUpdates(t *testing.T) {
	devDir := t.TempDir()
	procDir := t.TempDir()
	ngm := NewNvidiaGPUManager(devDir, procDir, nil, GPUConfig{})
	ngm.registerDevice("nvidia0", nil)
	ngm.registerDevice("nvidia1", nil)

	const iters = 200
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < iters; i++ {
			if i%2 == 0 {
				ngm.SetUnhealthy("nvidia0", string(HealthReasonGPUReset))
			} else {
				ngm.SetHealthy("nvidia0", string(HealthReasonGPUReset))
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < iters; i++ {
			specs, err := ngm.DeviceSpec("nvidia1")
			if err != nil {
				t.Errorf("DeviceSpec(nvidia1) unexpected err: %v", err)
				return
			}
			if len(specs) != 1 {
				t.Errorf("DeviceSpec(nvidia1) len = %d, want 1", len(specs))
				return
			}
			_, _ = ngm.DeviceSpec("nvidia0")
		}
	}()
	wg.Wait()
}

func TestSetUnhealthyAndSetHealthyReasons(t *testing.T) {
	devDir := t.TempDir()
	procDir := t.TempDir()
	ngm := NewNvidiaGPUManager(devDir, procDir, nil, GPUConfig{})
	ngm.registerDevice("nvidia0", nil)
	ngm.registerDevice("nvidia1", nil)

	// Empty reasons are rejected and must not mutate device health or clear active taints.
	ngm.SetUnhealthy("nvidia0", "")
	if got := ngm.DeviceHealth("nvidia0"); got != pluginapi.Healthy {
		t.Fatalf("after empty-reason SetUnhealthy, health = %q, want Healthy", got)
	}

	// Adding two independent reasons (gpu-reset + xid) keeps nvidia0 Unhealthy
	// when only gpu-reset is cleared (e.g. pre-reset abort) or empty reason is passed.
	ngm.SetUnhealthy("nvidia0/vgpu0", string(HealthReasonGPUReset))
	if got := ngm.DeviceHealth("nvidia0"); got != pluginapi.Unhealthy {
		t.Fatalf("after gpu-reset SetUnhealthy, health = %q, want Unhealthy", got)
	}
	ngm.SetUnhealthy("nvidia0", string(HealthReasonXID))
	ngm.SetHealthy("nvidia0", "")
	if got := ngm.DeviceHealth("nvidia0"); got != pluginapi.Unhealthy {
		t.Fatalf("after empty-reason SetHealthy, health = %q, want Unhealthy", got)
	}
	ngm.SetHealthy("nvidia0/vgpu0", string(HealthReasonGPUReset))
	if got := ngm.DeviceHealth("nvidia0"); got != pluginapi.Unhealthy {
		t.Fatalf("after clearing only gpu-reset with xid still active, health = %q, want Unhealthy", got)
	}

	// Clearing xid explicitly (as post-reset recovery does) transitions nvidia0 back to Healthy.
	ngm.SetHealthy("nvidia0", string(HealthReasonXID))
	if got := ngm.DeviceHealth("nvidia0"); got != pluginapi.Healthy {
		t.Fatalf("after clearing xid, health = %q, want Healthy", got)
	}

	// Subsequent single-reason taint/clear round-trip transitions cleanly back to Healthy.
	ngm.SetUnhealthy("nvidia1", string(HealthReasonGPUReset))
	if got := ngm.DeviceHealth("nvidia1"); got != pluginapi.Unhealthy {
		t.Fatalf("nvidia1 health = %q, want Unhealthy", got)
	}
	ngm.SetHealthy("nvidia1", string(HealthReasonGPUReset))
	if got := ngm.DeviceHealth("nvidia1"); got != pluginapi.Healthy {
		t.Fatalf("nvidia1 health after clearing single reason = %q, want Healthy", got)
	}

	// healthNotify must be buffered and signaled without blocking when ListAndWatch is absent.
	select {
	case <-ngm.healthNotify:
	default:
		t.Fatal("expected healthNotify signal after SetUnhealthy/SetHealthy")
	}
}
