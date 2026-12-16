package kubernetes

import "strings"

const defaultPauseImage = "registry.k8s.io/pause:3.10.2"

const kubeletService = `[Unit]
Description=kubelet: The Kubernetes Node Agent
Documentation=https://kubernetes.io/docs/
Wants=network-online.target
After=network-online.target containerd.service

[Service]
ExecStart=/usr/bin/kubelet
Restart=always
StartLimitInterval=0
RestartSec=10

[Install]
WantedBy=multi-user.target
`

const kubeadmDropin = `[Service]
Environment="KUBELET_KUBECONFIG_ARGS=--bootstrap-kubeconfig=/etc/kubernetes/bootstrap-kubelet.conf --kubeconfig=/etc/kubernetes/kubelet.conf"
Environment="KUBELET_CONFIG_ARGS=--config=/var/lib/kubelet/config.yaml"
EnvironmentFile=-/var/lib/kubelet/kubeadm-flags.env
EnvironmentFile=-/etc/default/kubelet
ExecStart=
ExecStart=/usr/bin/kubelet $KUBELET_KUBECONFIG_ARGS $KUBELET_CONFIG_ARGS $KUBELET_KUBEADM_ARGS $KUBELET_EXTRA_ARGS
`

const containerdService = `[Unit]
Description=containerd container runtime
Documentation=https://containerd.io
After=network.target local-fs.target dbus.service

[Service]
ExecStartPre=-/sbin/modprobe overlay
ExecStart=/usr/bin/containerd
Type=notify
Delegate=yes
KillMode=process
Restart=always
RestartSec=5
LimitNPROC=infinity
LimitCORE=infinity
LimitNOFILE=infinity
TasksMax=infinity
OOMScoreAdjust=-999

[Install]
WantedBy=multi-user.target
`

const containerdConfigV3 = `version = 3

imports = ["/etc/containerd/conf.d/*.toml"]

[plugins]
  [plugins.'io.containerd.cri.v1.images'.pinned_images]
    sandbox = "` + defaultPauseImage + `"
  [plugins.'io.containerd.cri.v1.images'.registry]
    config_path = '/etc/containerd/certs.d'
  [plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runc]
    runtime_type = 'io.containerd.runc.v2'
  [plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runc.options]
    SystemdCgroup = true
`

const containerdConfigV2 = `version = 2

imports = ["/etc/containerd/conf.d/*.toml"]

[plugins."io.containerd.grpc.v1.cri"]
  sandbox_image = "` + defaultPauseImage + `"
  [plugins."io.containerd.grpc.v1.cri".registry]
    config_path = "/etc/containerd/certs.d"
  [plugins."io.containerd.grpc.v1.cri".containerd.runtimes.runc]
    runtime_type = "io.containerd.runc.v2"
    [plugins."io.containerd.grpc.v1.cri".containerd.runtimes.runc.options]
      SystemdCgroup = true
`

// RenderContainerdConfig returns a containerd v3 config for containerd >= 2.0.0,
// or a v2 config for containerd 1.x.
func RenderContainerdConfig(containerdVersion string) string {
	v := strings.TrimPrefix(strings.TrimSpace(containerdVersion), "v")
	if strings.HasPrefix(v, "1.") {
		return containerdConfigV2
	}
	return containerdConfigV3
}

const sysctlCRISettings = `net.bridge.bridge-nf-call-iptables  = 1
net.bridge.bridge-nf-call-ip6tables = 1
net.ipv4.ip_forward                 = 1
`

const k8sKernelModules = `overlay
br_netfilter
`

const systemdPreset = `enable containerd.service
enable kubelet.service
`

const preloadImagesService = `[Unit]
Description=Import pre-pulled Kubernetes control-plane images into containerd
After=containerd.service
Requires=containerd.service
Before=kubelet.service
ConditionPathExists=/var/lib/image-builder/preloaded-images.tar
ConditionPathExists=!/var/lib/image-builder/.preloaded

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/bin/sh -c '/usr/bin/ctr -n k8s.io images import /var/lib/image-builder/preloaded-images.tar && touch /var/lib/image-builder/.preloaded'

[Install]
WantedBy=multi-user.target
`
