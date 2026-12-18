# NRI Device Injector Plugin

Based on [containerd NRI](https://github.com/containerd/nri/tree/main) and the [example plugin](https://github.com/containerd/nri/tree/main/plugins/device-injector), this device injector plugin injects allowlisted NVIDIA GPU and GPUDirect character devices into containers specified by pod annotations.

## To annotate pod with device injections
Devices are annotated with the key `devices.gke.io/container.$CONTAINER_NAME` to have devices injected into `$CONTAINER_NAME`:
```yaml
annotations:
    devices.gke.io/container.$CONTAINER_NAME: |+
        - path: $PATH
```
Only `path` is accepted. Device major/minor numbers, permissions, UID, and GID are read directly from the host device node via `lstat`. Permitted character device paths are:
- `/dev/nvidia[0-9]+`
- `/dev/nvidiactl`
- `/dev/nvidia-uvm`
- `/dev/dmabuf_import_helper`
- `/dev/nvidia-caps/nvidia-cap[0-9]+`

Requested paths are checked against the kubelet PodResources API (`/var/lib/kubelet/pod-resources/kubelet.sock`, mounted by `nri-device-injector.yaml`). The plugin fails closed if the pod holds no `nvidia.com/gpu` devices, the kubelet socket is unavailable, or the annotation requests an unallocated or unknown `nvidia-cap*` path. When a pod holds at least one GPU, `master` skips unallocated `/dev/nvidia[0-9]+` paths and global `mig/config` and `mig/monitor` capabilities with a warning (promoted `v1.36.8-gke.0` images fail closed on unallocated `/dev/nvidia[0-9]+` paths as well, skipping only global `mig/config` and `mig/monitor` capabilities).

Example annotation to inject 3 GPU devices into container `test`:
```yaml
annotations:
    devices.gke.io/container.test: |+
        - path: /dev/nvidia0
        - path: /dev/nvidia1
        - path: /dev/nvidia2
```

## To deploy device injector plugin in GKE cluster
### Build device injector plugin image
From root of the repository, run:
  `docker build -f nri_device_injector/Dockerfile .`
### Apply device injector manifest
  `kubectl apply -f nri-device-injector.yaml`
The device injector enables NRI on the node and runs the NRI device injector plugin.
