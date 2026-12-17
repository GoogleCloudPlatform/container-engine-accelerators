// Copyright 2023 Google Inc. All Rights Reserved.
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
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	podresources "k8s.io/kubelet/pkg/apis/podresources/v1alpha1"
	"sigs.k8s.io/yaml"

	"github.com/containerd/nri/pkg/api"
	"github.com/containerd/nri/pkg/stub"
	log "github.com/sirupsen/logrus"
)

const (
	deviceKeyPrefix    = "devices.gke.io"
	ctrDeviceKeyPrefix = deviceKeyPrefix + "/container."
	pluginName         = "device_injector_nri"
	pluginIdx          = "10"
	charDevice         = "c"

	gpuResourceName       = "nvidia.com/gpu"
	podResourcesSocket    = "/var/lib/kubelet/pod-resources/kubelet.sock"
	nvidiaCapabilitiesDir = "/proc/driver/nvidia/capabilities"
	// Must stay below NRI's plugin request timeout (2s by default).
	podResourcesTimeout = time.Second
)

var (
	devicePathPattern    = regexp.MustCompile(`^/dev/(nvidia[0-9]+|nvidiactl|nvidia-uvm|dmabuf_import_helper|nvidia-caps/nvidia-cap[0-9]+)$`)
	gpuDevicePathPattern = regexp.MustCompile(`^/dev/nvidia[0-9]+$`)

	// Device IDs advertised by the GPU device plugin: nvidia0, nvidia0/vgpu3,
	// nvidia0/gi1 and nvidia0/gi1/vgpu3.
	gpuDeviceIDPattern  = regexp.MustCompile(`^nvidia([0-9]+)(?:/gi([0-9]+))?(?:/vgpu[0-9]+)?$`)
	capMinorPattern     = regexp.MustCompile(`DeviceFileMinor: ([0-9]+)`)
	sharedDevicePaths   = []string{"/dev/nvidiactl", "/dev/nvidia-uvm", "/dev/dmabuf_import_helper"}
	gpuInstanceDirRegex = regexp.MustCompile(`^gi[0-9]+$`)
)

// gpuAllocationLister returns the nvidia.com/gpu device IDs that the kubelet
// allocated to the containers of the given pod.
type gpuAllocationLister func(ctx context.Context, namespace, name string) ([]string, error)

type device struct {
	Path string `json:"path"`
}

type lstatFunc func(string, *unix.Stat_t) error

type plugin struct {
	stub            stub.Stub
	lstat           lstatFunc
	allocations     gpuAllocationLister
	capabilitiesDir string
}

func main() {
	opts := []stub.Option{
		stub.WithPluginName(pluginName),
		stub.WithPluginIdx(pluginIdx),
	}

	p := &plugin{
		lstat:           unix.Lstat,
		allocations:     kubeletGPUAllocations(podResourcesSocket),
		capabilitiesDir: nvidiaCapabilitiesDir,
	}
	var err error
	if p.stub, err = stub.New(p, append(opts, stub.WithOnClose(p.onClose))...); err != nil {
		log.Errorf("Failed to create plugin stub: %v", err)
		os.Exit(1)
	}

	if err := p.stub.Run(context.Background()); err != nil {
		log.Errorf("plugin exited with error %v", err)
		os.Exit(1)
	}
}

func (p *plugin) onClose() {
	log.Info("NRI connection closed")
}

// CreateContainer handles CreateContainer requests from containerd NRI.
func (p *plugin) CreateContainer(ctx context.Context, pod *api.PodSandbox, container *api.Container) (*api.ContainerAdjustment, []*api.ContainerUpdate, error) {
	if pod == nil || container == nil {
		return nil, nil, nil
	}

	ctrName := container.Name
	l := log.WithFields(log.Fields{"container": ctrName, "pod": pod.Name, "namespace": pod.Namespace})
	defer l.Info("Finished CreateContainer")
	l.Info("Started CreateContainer")

	deviceKey := ctrDeviceKeyPrefix + ctrName
	rawAnnotation, hasAnnotation := pod.Annotations[deviceKey]
	if !hasAnnotation || strings.TrimSpace(rawAnnotation) == "" {
		l.Debug("No devices annotated")
		return &api.ContainerAdjustment{}, nil, nil
	}

	devices, err := parseDevices(deviceKey, rawAnnotation)
	if err != nil {
		l.WithError(err).Warn("Failed to parse devices from pod annotation")
		return nil, nil, err
	}
	adjust := &api.ContainerAdjustment{}
	if len(devices) == 0 {
		l.Debug("No devices annotated")
		return adjust, nil, nil
	}

	// The annotation may only share devices the kubelet already allocated to
	// this pod with another container of the same pod.
	permitted, err := p.permittedDevicePaths(ctx, pod)
	if err != nil {
		l.WithError(err).Warn("Rejected device injection")
		return nil, nil, err
	}
	var toInject []device
	for _, d := range devices {
		if !permitted[d.Path] {
			if len(permitted) > 0 && isGlobalMIGCapability(p.capabilitiesDir, d.Path) {
				l.WithField("device", d.Path).Warn("Skipping global MIG capability device")
				continue
			}
			if len(permitted) > 0 && gpuDevicePathPattern.MatchString(d.Path) {
				l.WithField("device", d.Path).Warn("Skipping unallocated GPU device")
				continue
			}
			err := fmt.Errorf("device %q is not allocated to pod %s/%s", d.Path, pod.Namespace, pod.Name)
			l.WithError(err).Warn("Rejected device injection")
			return nil, nil, err
		}
		toInject = append(toInject, d)
	}

	for _, d := range toInject {
		l.WithField("device", d.Path).Info("Annotated device")
		deviceNRI, err := toNRIDevice(d.Path, p.lstat)
		if err != nil {
			l.WithField("device", d.Path).WithError(err).Warn("Failed to resolve host device")
			return nil, nil, err
		}
		adjust.AddDevice(deviceNRI)
		l.WithField("device", d.Path).Info("Injected device")
	}
	return adjust, nil, nil
}

func parseDevices(deviceKey, rawAnnotation string) ([]device, error) {
	var parsedDevices []device
	if err := yaml.UnmarshalStrict([]byte(rawAnnotation), &parsedDevices); err != nil {
		return nil, fmt.Errorf("invalid device annotation %q: %w", deviceKey, err)
	}

	seen := make(map[string]bool, len(parsedDevices))
	var devices []device
	for _, d := range parsedDevices {
		if err := validateDevicePath(d.Path); err != nil {
			return nil, fmt.Errorf("invalid device annotation %q: %v", deviceKey, err)
		}
		if seen[d.Path] {
			continue
		}
		seen[d.Path] = true
		devices = append(devices, d)
	}
	return devices, nil
}

func validateDevicePath(path string) error {
	if path == "" {
		return fmt.Errorf("device path cannot be empty")
	}
	if !devicePathPattern.MatchString(path) {
		return fmt.Errorf("device path %q is not in the allowlist", path)
	}
	return nil
}

func toNRIDevice(path string, lstat lstatFunc) (*api.LinuxDevice, error) {
	if err := validateDevicePath(path); err != nil {
		return nil, err
	}
	if lstat == nil {
		lstat = unix.Lstat
	}

	// Reject symlinked parent directories under /dev.
	if dir := filepath.Dir(path); dir != "/dev" {
		var dirStat unix.Stat_t
		if err := lstat(dir, &dirStat); err != nil {
			return nil, fmt.Errorf("lstat parent directory %q: %v", dir, err)
		}
		if (dirStat.Mode & unix.S_IFMT) != unix.S_IFDIR {
			return nil, fmt.Errorf("parent path %q is not a directory (mode %#o)", dir, dirStat.Mode)
		}
	}

	var stat unix.Stat_t
	if err := lstat(path, &stat); err != nil {
		return nil, fmt.Errorf("lstat device path %q: %v", path, err)
	}
	if (stat.Mode & unix.S_IFMT) != unix.S_IFCHR {
		return nil, fmt.Errorf("device path %q is not a character device (mode %#o)", path, stat.Mode)
	}

	devNumber := uint64(stat.Rdev)
	fileMode := os.FileMode(stat.Mode) & os.ModePerm
	return &api.LinuxDevice{
		Path:     path,
		Type:     charDevice,
		Major:    int64(unix.Major(devNumber)),
		Minor:    int64(unix.Minor(devNumber)),
		FileMode: api.FileMode(fileMode),
		Uid:      api.UInt32(stat.Uid),
		Gid:      api.UInt32(stat.Gid),
	}, nil
}

// permittedDevicePaths returns the host device nodes the pod is entitled to:
// the nodes the GPU device plugin attaches for the nvidia.com/gpu devices the
// kubelet allocated to the pod, plus the shared NVIDIA nodes when the pod
// holds at least one GPU. It fails closed.
func (p *plugin) permittedDevicePaths(ctx context.Context, pod *api.PodSandbox) (map[string]bool, error) {
	if p.allocations == nil {
		return nil, fmt.Errorf("GPU allocations are unavailable")
	}
	ids, err := p.allocations(ctx, pod.Namespace, pod.Name)
	if err != nil {
		return nil, fmt.Errorf("looking up GPU allocations of pod %s/%s: %v", pod.Namespace, pod.Name, err)
	}
	permitted := make(map[string]bool)
	for _, id := range ids {
		m := gpuDeviceIDPattern.FindStringSubmatch(id)
		if m == nil {
			return nil, fmt.Errorf("unrecognized GPU device ID %q", id)
		}
		gpu, gi := m[1], m[2]
		permitted["/dev/nvidia"+gpu] = true
		minors, err := migCapabilityMinors(p.capabilitiesDir, gpu, gi)
		if err != nil {
			return nil, err
		}
		for _, minor := range minors {
			permitted["/dev/nvidia-caps/nvidia-cap"+minor] = true
		}
	}
	if len(permitted) > 0 {
		for _, path := range sharedDevicePaths {
			permitted[path] = true
		}
	}
	return permitted, nil
}

// isGlobalMIGCapability reports whether devicePath matches mig/config or
// mig/monitor on the host. When a pod already holds a valid GPU allocation,
// these are skipped with a warning so legacy G4 nvidia-cap1..4 annotations
// continue working without exposing node-wide MIG control.
func isGlobalMIGCapability(capabilitiesDir, devicePath string) bool {
	if capabilitiesDir == "" || !strings.HasPrefix(devicePath, "/dev/nvidia-caps/nvidia-cap") {
		return false
	}
	for _, rel := range []string{"mig/config", "mig/monitor"} {
		content, err := os.ReadFile(filepath.Join(capabilitiesDir, rel))
		if err != nil {
			continue
		}
		if m := capMinorPattern.FindSubmatch(content); m != nil {
			if devicePath == "/dev/nvidia-caps/nvidia-cap"+string(m[1]) {
				return true
			}
		}
	}
	return false
}

// migCapabilityMinors returns the nvidia-caps minors of the GPU instance and
// compute instance access nodes of gpu (of one GPU instance when gi is set),
// the same nodes the device plugin attaches. mig/config and mig/monitor are
// never returned.
func migCapabilityMinors(capabilitiesDir, gpu, gi string) ([]string, error) {
	migDir := filepath.Join(capabilitiesDir, "gpu"+gpu, "mig")
	var instances []string
	if gi != "" {
		instances = []string{"gi" + gi}
	} else {
		entries, err := os.ReadDir(migDir)
		if os.IsNotExist(err) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("reading %q: %v", migDir, err)
		}
		for _, e := range entries {
			if gpuInstanceDirRegex.MatchString(e.Name()) {
				instances = append(instances, e.Name())
			}
		}
	}
	var minors []string
	for _, instance := range instances {
		for _, access := range []string{"access", "ci0/access"} {
			file := filepath.Join(migDir, instance, access)
			content, err := os.ReadFile(file)
			if err != nil {
				return nil, fmt.Errorf("reading %q: %v", file, err)
			}
			m := capMinorPattern.FindSubmatch(content)
			if m == nil {
				return nil, fmt.Errorf("no DeviceFileMinor in %q", file)
			}
			minors = append(minors, string(m[1]))
		}
	}
	return minors, nil
}

// kubeletGPUAllocations reads allocations from the kubelet PodResources API.
func kubeletGPUAllocations(socket string) gpuAllocationLister {
	return func(ctx context.Context, namespace, name string) ([]string, error) {
		conn, err := grpc.NewClient("unix://"+socket, grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			return nil, err
		}
		defer conn.Close()
		ctx, cancel := context.WithTimeout(ctx, podResourcesTimeout)
		defer cancel()
		resp, err := podresources.NewPodResourcesListerClient(conn).List(ctx, &podresources.ListPodResourcesRequest{})
		if err != nil {
			return nil, err
		}
		var ids []string
		matches := 0
		for _, pr := range resp.GetPodResources() {
			if pr.GetNamespace() != namespace || pr.GetName() != name {
				continue
			}
			matches++
			for _, c := range pr.GetContainers() {
				for _, d := range c.GetDevices() {
					if d.GetResourceName() == gpuResourceName {
						ids = append(ids, d.GetDeviceIds()...)
					}
				}
			}
		}
		if matches != 1 {
			return nil, fmt.Errorf("kubelet reports %d pods named %s/%s, want exactly 1", matches, namespace, name)
		}
		return ids, nil
	}
}
