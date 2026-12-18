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

package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	gpumanager "github.com/GoogleCloudPlatform/container-engine-accelerators/pkg/gpu/nvidia"
	"github.com/GoogleCloudPlatform/container-engine-accelerators/pkg/gpu/nvidia/gpusharing"
	"github.com/GoogleCloudPlatform/container-engine-accelerators/pkg/gpu/nvidia/metrics"
	"github.com/GoogleCloudPlatform/container-engine-accelerators/pkg/gpu/nvidia/reset"
	"github.com/prometheus/client_golang/prometheus"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	pluginapi "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"
)

func TestConfigFromGPUConfig(t *testing.T) {
	cfg := gpumanager.GPUConfig{
		GPUPartitionSize:   "1g.23gb",
		GPUFractionDivisor: 2,
		GPUSharingConfig: gpumanager.GPUSharingConfig{
			GPUSharingStrategy:     gpusharing.MPS,
			MaxSharedClientsPerGPU: 8,
		},
	}
	got := ConfigFromGPUConfig(cfg)
	want := reset.Config{
		PartitionSize:          "1g.23gb",
		Sharing:                gpusharing.MPS,
		MaxSharedClientsPerGPU: 8,
		FractionDivisor:        2,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ConfigFromGPUConfig = %+v, want %+v", got, want)
	}

	legacyCfg := gpumanager.GPUConfig{
		MaxTimeSharedClientsPerGPU: 4,
		GPUSharingConfig: gpumanager.GPUSharingConfig{
			GPUSharingStrategy:     gpusharing.MPS,
			MaxSharedClientsPerGPU: 8,
		},
	}
	gotLegacy := ConfigFromGPUConfig(legacyCfg)
	wantLegacy := reset.Config{
		Sharing:                gpusharing.TimeSharing,
		MaxSharedClientsPerGPU: 4,
	}
	if !reflect.DeepEqual(gotLegacy, wantLegacy) {
		t.Errorf("ConfigFromGPUConfig (legacy override) = %+v, want %+v", gotLegacy, wantLegacy)
	}
}

type fakeMonitor struct {
	name      string
	ops       *[]string
	startErr  error
	refreshed map[string]pluginapi.Device
}

func (f *fakeMonitor) Stop() {
	*f.ops = append(*f.ops, f.name+".Stop")
}

func (f *fakeMonitor) Start() error {
	*f.ops = append(*f.ops, f.name+".Start")
	return f.startErr
}

func (f *fakeMonitor) RefreshDevices(devices map[string]pluginapi.Device) {
	*f.ops = append(*f.ops, f.name+".RefreshDevices")
	f.refreshed = devices
}

func TestPluginMonitors_StopStartAndNilSafety(t *testing.T) {
	// Typed-nil concrete pointers must not panic on Stop, Start, or RefreshDevices.
	nilMonitors := newPluginMonitors(nil, nil, nil)
	nilMonitors.Stop()
	nilMonitors.RefreshDevices()
	if err := nilMonitors.Start(); err != nil {
		t.Fatalf("nilMonitors.Start() unexpected error: %v", err)
	}

	ngm := gpumanager.NewNvidiaGPUManager(t.TempDir(), t.TempDir(), nil, gpumanager.GPUConfig{GPUPartitionSize: "1g.5gb"})
	ngm.SetHealthy("nvidia0/gi2", reset.ReasonGPUReset)

	var ops []string
	hcMon := &fakeMonitor{name: "hc", ops: &ops}
	m := &pluginMonitors{
		deviceLister:  ngm.ListPhysicalDevices,
		healthChecker: hcMon,
		metricServer:  &fakeMonitor{name: "ms", ops: &ops},
	}
	m.Stop()
	if err := m.Start(); err != nil {
		t.Fatalf("Start() unexpected error: %v", err)
	}
	wantOps := []string{"hc.Stop", "ms.Stop", "hc.RefreshDevices", "hc.Start", "ms.Start"}
	if !reflect.DeepEqual(ops, wantOps) {
		t.Errorf("monitor ops = %v, want %v", ops, wantOps)
	}
	if _, ok := hcMon.refreshed["nvidia0/gi2"]; !ok {
		t.Errorf("expected refreshed devices to include nvidia0/gi2, got %v", hcMon.refreshed)
	}

	// Verify both Start() methods are called even if the first fails.
	ops = nil
	mErr := &pluginMonitors{
		healthChecker: &fakeMonitor{name: "hc", ops: &ops, startErr: errors.New("hc boom")},
		metricServer:  &fakeMonitor{name: "ms", ops: &ops},
	}
	if err := mErr.Start(); err == nil {
		t.Fatal("expected error from Start when healthChecker fails")
	}
	if !reflect.DeepEqual(ops, []string{"hc.Start", "ms.Start"}) {
		t.Errorf("ops on partial error = %v, want [hc.Start ms.Start]", ops)
	}
}

type stubNVML struct{}

func (stubNVML) Init() error                                 { return nil }
func (stubNVML) Shutdown() error                             { return nil }
func (stubNVML) PCIBusID(reset.PhysicalGPU) (string, error)  { return "0000:00:04.0", nil }
func (stubNVML) Processes(reset.PhysicalGPU) ([]int, error)  { return nil, nil }
func (stubNVML) FabricReady(reset.PhysicalGPU) (bool, error) { return true, nil }
func (stubNVML) Persistence(reset.PhysicalGPU) (bool, error) { return true, nil }
func (stubNVML) SetPersistence(reset.PhysicalGPU, bool) error {
	return nil
}

func TestNewWatcher_ValidationAndStartupIntegration(t *testing.T) {
	ngm := gpumanager.NewNvidiaGPUManager(t.TempDir(), t.TempDir(), nil, gpumanager.GPUConfig{})
	ngm.SetUnhealthy("nvidia0", reset.ReasonGPUReset)

	if _, err := newWatcher(nil, "node-1", gpumanager.GPUConfig{}, ngm, nil, nil, stubNVML{}); err == nil {
		t.Error("expected error when kubeClient is nil")
	}
	cs := fake.NewSimpleClientset()
	if _, err := newWatcher(cs, "", gpumanager.GPUConfig{}, ngm, nil, nil, stubNVML{}); err == nil {
		t.Error("expected error when nodeName is empty")
	}
	if _, err := newWatcher(cs, "node-1", gpumanager.GPUConfig{}, nil, nil, nil, stubNVML{}); err == nil {
		t.Error("expected error when ngm is nil")
	}

	node := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "node-1",
			Labels: map[string]string{
				reset.TriggerLabel: "0",
			},
		},
	}
	cs = fake.NewSimpleClientset(node)
	ms := metrics.NewMetricServer(1000, 0, "/metrics")
	reg := prometheus.NewRegistry()

	watcher, err := newWatcher(cs, "node-1", gpumanager.GPUConfig{}, ngm, newPluginMonitors(ngm, nil, ms), reg, stubNVML{})
	if err != nil {
		t.Fatalf("newWatcher: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	doneCh := make(chan error, 1)
	go func() {
		doneCh <- watcher.Start(ctx)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		gotNode, err := cs.CoreV1().Nodes().Get(context.Background(), "node-1", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if raw := gotNode.Annotations[reset.StatusDetailsAnnotation]; raw != "" {
			var st reset.Status
			if err := json.Unmarshal([]byte(raw), &st); err != nil {
				t.Fatal(err)
			}
			if st.LastRequest.OverallStatus == reset.CodeInterrupted {
				if gotLbl := gotNode.Labels[reset.StatusLabel]; gotLbl != string(reset.CodeInterrupted) {
					t.Fatalf("node label %s = %q, want %q", reset.StatusLabel, gotLbl, reset.CodeInterrupted)
				}
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for watcher to record CodeInterrupted")
		}
		time.Sleep(10 * time.Millisecond)
	}

	cancel()
	if err := <-doneCh; err != nil {
		t.Fatalf("watcher.Start: %v", err)
	}

	// Startup crash recovery verified NVML/fabric, converged noopMode, and cleared gpu-reset + xid.
	if got := ngm.DeviceHealth("nvidia0"); got != pluginapi.Healthy {
		t.Errorf("ngm.DeviceHealth(nvidia0) = %q, want %q", got, pluginapi.Healthy)
	}
}
