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

// Package plugin wires the GPU reset controller into the NVIDIA device plugin.
package plugin

import (
	"errors"
	"fmt"

	gpumanager "github.com/GoogleCloudPlatform/container-engine-accelerators/pkg/gpu/nvidia"
	"github.com/GoogleCloudPlatform/container-engine-accelerators/pkg/gpu/nvidia/gpusharing"
	healthcheck "github.com/GoogleCloudPlatform/container-engine-accelerators/pkg/gpu/nvidia/health_check"
	"github.com/GoogleCloudPlatform/container-engine-accelerators/pkg/gpu/nvidia/metrics"
	"github.com/GoogleCloudPlatform/container-engine-accelerators/pkg/gpu/nvidia/mig"
	"github.com/GoogleCloudPlatform/container-engine-accelerators/pkg/gpu/nvidia/reset"
	"github.com/golang/glog"
	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/client-go/kubernetes"
	pluginapi "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"
)

// DeviceManager is the subset of the NVIDIA device plugin manager needed by
// the reset controller. *nvidiaGPUManager satisfies this interface directly.
type DeviceManager interface {
	reset.Devices
	ListPhysicalDevices() map[string]pluginapi.Device
	MIGDeviceManager() *mig.DeviceManager
}

type stoppableMonitor interface {
	Stop()
	Start() error
}

type pluginMonitors struct {
	deviceLister  func() map[string]pluginapi.Device
	healthChecker stoppableMonitor
	metricServer  stoppableMonitor
}

func newPluginMonitors(ngm DeviceManager, hc *healthcheck.GPUHealthChecker, ms *metrics.MetricServer) *pluginMonitors {
	var m pluginMonitors
	if ngm != nil {
		m.deviceLister = ngm.ListPhysicalDevices
	}
	if hc != nil {
		m.healthChecker = hc
	}
	if ms != nil {
		m.metricServer = ms
	}
	return &m
}

func (m *pluginMonitors) RefreshDevices() {
	if m == nil || m.deviceLister == nil || m.healthChecker == nil {
		return
	}
	if rf, ok := m.healthChecker.(interface {
		RefreshDevices(map[string]pluginapi.Device)
	}); ok {
		rf.RefreshDevices(m.deviceLister())
	}
}

func (m *pluginMonitors) Stop() {
	if m == nil {
		return
	}
	if m.healthChecker != nil {
		m.healthChecker.Stop()
	}
	if m.metricServer != nil {
		m.metricServer.Stop()
	}
}

func (m *pluginMonitors) Start() error {
	if m == nil {
		return nil
	}
	var errs []error
	if m.healthChecker != nil {
		m.RefreshDevices()
		if err := m.healthChecker.Start(); err != nil {
			errs = append(errs, fmt.Errorf("start GPU health checker: %w", err))
		}
	}
	if m.metricServer != nil {
		if err := m.metricServer.Start(); err != nil {
			errs = append(errs, fmt.Errorf("start GPU metric server: %w", err))
		}
	}
	return errors.Join(errs...)
}

// ConfigFromGPUConfig translates the device plugin's GPUConfig into reset.Config.
func ConfigFromGPUConfig(gpuConfig gpumanager.GPUConfig) reset.Config {
	sharing := gpuConfig.GPUSharingConfig.GPUSharingStrategy
	maxClients := gpuConfig.GPUSharingConfig.MaxSharedClientsPerGPU
	if gpuConfig.MaxTimeSharedClientsPerGPU > 0 {
		sharing = gpusharing.TimeSharing
		maxClients = gpuConfig.MaxTimeSharedClientsPerGPU
	}
	return reset.Config{
		PartitionSize:          gpuConfig.GPUPartitionSize,
		Sharing:                sharing,
		MaxSharedClientsPerGPU: maxClients,
		FractionDivisor:        gpuConfig.GPUFractionDivisor,
	}
}

// NewWatcher builds a GPU reset Watcher wired to the device plugin's manager,
// health checker, and metrics server.
func NewWatcher(
	kubeClient kubernetes.Interface,
	nodeName string,
	gpuConfig gpumanager.GPUConfig,
	ngm DeviceManager,
	hc *healthcheck.GPUHealthChecker,
	ms *metrics.MetricServer,
) (*reset.Watcher, error) {
	return newWatcher(kubeClient, nodeName, gpuConfig, ngm, newPluginMonitors(ngm, hc, ms), ms.Registerer(), reset.NewNVML())
}

func newWatcher(
	kubeClient kubernetes.Interface,
	nodeName string,
	gpuConfig gpumanager.GPUConfig,
	ngm DeviceManager,
	monitors reset.Monitors,
	reg prometheus.Registerer,
	nvmlAdapter reset.NVML,
) (*reset.Watcher, error) {
	if kubeClient == nil {
		return nil, errors.New("kubernetes client is nil")
	}
	if nodeName == "" {
		return nil, errors.New("NODE_NAME environment variable not set")
	}
	if ngm == nil {
		return nil, errors.New("GPU device manager is nil")
	}
	if nvmlAdapter == nil {
		nvmlAdapter = reset.NewNVML()
	}
	cfg := ConfigFromGPUConfig(gpuConfig)
	mode := reset.NewMode(
		cfg,
		reset.WithMIGDevices(ngm.MIGDeviceManager()),
		reset.WithNVML(nvmlAdapter),
	)
	runner := reset.NewRunner(cfg, mode, ngm, monitors, nvmlAdapter)
	if reg != nil {
		if err := runner.Register(reg); err != nil {
			glog.Warningf("Failed to register GPU reset metrics: %v", err)
		}
	}
	nodeWriter := reset.NewNodeWriter(kubeClient, nodeName)
	return reset.NewWatcher(kubeClient, nodeName, runner, nodeWriter), nil
}
