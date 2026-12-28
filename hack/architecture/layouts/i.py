"""I: GPU provisioning: from Terraform and the node group to a GPU node that takes work."""
from engine import INK, Diagram

BADGES = {}
X = [104 + 256 * i for i in range(6)]
EKS = 'tf:cluster/module.eks'
CTL = 'go:internal/controller/'


def build():
    d = Diagram('I-gpu-provisioning', 'From Terraform to a working GPU node', h=816, clean=True, fs=17, sfs=15)
    y1, y2, y3 = 160, 408, 672

    d.group('aws', 24, 72, 1280, 200, 'Provisioning', 'path:infra/aws/cluster/eks.tf', stroke='#7D8998', rx=8)
    ks = d.node('ks', X[0], y1, 'timer', ['Session script', 'Bash'], 'path:hack/eks-gitops-session.sh', owner='aws')
    tf = d.node('tf', X[1], y1, 'terraform', ['Cluster root', 'Terraform'], 'path:infra/aws/cluster/versions.tf', owner='aws')
    qt = d.node('quota', X[2], y1, 'checklist', ['Quota and', '+zone checks'], ['tf:cluster/terraform_data.gpu_quota', 'tf:cluster/terraform_data.gpu_placement'], owner='aws')
    ng = d.node('ng', X[3], y1, 'ng', ['GPU node group', 'Amazon EKS'], EKS + '?eks_managed_node_groups.gpu.ami_type="AL2023_x86_64_NVIDIA"', owner='aws')
    ec = d.node('ec2', X[4], y1, 'g5', ['GPU instance', 'g5.xlarge'], 'tf:cluster/var.gpu_single_node_instance_type?default="g5.xlarge"', owner='aws')
    ar = d.node('argo', X[5], y1, 'argo', ['Argo CD'], 'tf:argo-bootstrap/helm_release.argocd')
    d.edge('p1', [d.R(ks), d.L(tf)], 'ctrl', 'ks', 'tf', 'text:hack/eks-gitops-session.sh#terraform -chdir="$CLUSTER_DIR"', label='apply', label_at=(256, 176))
    d.edge('p2', [d.R(tf), d.L(qt)], 'ctrl', 'tf', 'quota', 'tf:cluster/terraform_data.gpu_quota', label='plan', label_at=(512, 176))
    d.edge('p3', [d.R(qt), d.L(ng)], 'ctrl', 'quota', 'ng', EKS + '?eks_managed_node_groups.gpu.desired_size=0&eks_managed_node_groups.gpu_single.desired_size=0&eks_managed_node_groups.gpu_shared.desired_size=0', label='create empty', label_at=(768, 176))
    d.edge('p4', [d.T(ks), (128, 128), (896, 128), d.T(ng)], 'ctrl', 'ks', 'ng', 'text:hack/eks-gitops-session.sh#aws eks update-nodegroup-config', label='scale up', label_at=(512, 120))
    d.edge('p5', [d.R(ng), d.L(ec)], 'ctrl', 'ng', 'ec2', EKS + '?eks_managed_node_groups.gpu.capacity_type=local.gpu_capacity["gpu"]&eks_managed_node_groups.gpu_single.capacity_type=local.gpu_capacity["gpu_single"]', label='launch', label_at=(1024, 176))

    d.group('node', 24, 328, 1552, 184, 'GPU node', EKS + '?eks_managed_node_groups.gpu.taints.gpu.effect="NO_SCHEDULE"', icon='node', stroke='#ED7100', rx=8)
    ft = d.node('fault', X[0], y2, 'warning', ['Fault taint'], CTL + 'nodehealth_gpufault.go#ensureGPUFaultTaint', owner='node')
    dc = d.node('dcgm', X[1], y2, 'ds', ['DCGM exporter', 'NVIDIA'], 'k8s:config/dcgm-exporter/daemonset.yaml#DaemonSet/dcgm-exporter?spec.template.spec.tolerations.0.key=nvidia.com/gpu', owner='node')
    dp = d.node('dp', X[2], y2, 'ds', ['Device plugin', 'NVIDIA'], 'k8s:config/nvidia-device-plugin/daemonset.yaml#DaemonSet/nvidia-device-plugin?spec.template.spec.tolerations.0.key=nvidia.com/gpu', owner='node')
    kl = d.node('kl', X[3], y2, 'kubelet', ['Kubelet'], 'text:config/nvidia-device-plugin/daemonset.yaml#/var/lib/kubelet/device-plugins', owner='node')
    pd = d.node('pod', X[4], y2, 'pod', ['Training Pod'], CTL + 'mltrainingjob_controller.go#buildJob', owner='node')
    lb = d.node('label', X[5], y2, 'tag', ['Node labels', '+and GPU taint'], 'text:infra/aws/cluster/eks.tf#"platform.lkhun9311.github.io/train" = "true"', owner='node')
    d.edge('n0', [d.U(ec), (X[4] + 24, 328)], 'ctrl', 'ec2', 'node', EKS + '?authentication_mode="API"', label='joins', label_at=(X[4] + 34, 308), label_anchor='start')
    d.edge('n1', [d.U(ar), (X[5] + 24, 328)], 'ctrl', 'argo', 'node', 'k8s:config/argocd/nvidia-device-plugin.yaml#Application/gpu-platform-nvidia-device-plugin?spec.syncPolicy.automated.selfHeal=true', label='device plugin', label_at=(X[5] + 34, 300), label_anchor='start')
    d.edge('n2', [d.R(dp), d.L(kl)], 'ctrl', 'dp', 'kl', 'text:config/nvidia-device-plugin/daemonset.yaml#/var/lib/kubelet/device-plugins', label='nvidia.com/gpu', label_at=(768, 424))
    d.edge('n3', [d.R(kl), d.L(pd)], 'ctrl', 'kl', 'pod', CTL + 'mltrainingjob_controller.go#buildJob', label='start', label_at=(1024, 424))

    d.group('op', 24, 592, 1024, 192, 'Operator', 'k8s:config/manager/manager.yaml#Deployment/controller-manager', stroke='#8C4FFF', rx=8)
    nc = d.node('nc', X[0], y3, 'deploy', ['NodeHealth', '+controller'], CTL + 'nodehealth_controller.go#NodeHealthReconciler.Reconcile', owner='op')
    sc = d.node('scr', X[1], y3, 'pulse', ['DCGM scraper'], CTL + 'gpufault_source.go#GPUFaultSource.Tick', owner='op')
    nh = d.node('nh', X[2], y3, 'crd', ['NodeHealth'], 'crd:NodeHealth#spec.nodeName', owner='op')
    pv = d.node('prov', X[3], y3, 'deploy', ['NodeHealth', '+provisioner'], CTL + 'nodehealth_provision.go#NodeHealthProvisioner.Reconcile', owner='op')
    d.edge('h1', [d.T(nc), d.U(ft)], 'fault', 'nc', 'fault', CTL + 'nodehealth_gpufault.go#ensureGPUFaultTaint', label='taint', label_at=(X[0] + 34, 560), label_anchor='start')
    d.edge('h2', [d.U(dc), d.T(sc)], 'otel', 'dcgm', 'scr', CTL + 'gpufault_source.go#GPUFaultSource.scrapeNode', label='HTTP metrics', label_at=(X[1] + 34, 560), label_anchor='start', dash='6 4')
    d.edge('h3', [d.L(sc), d.R(nc)], 'otel', 'scr', 'nc', CTL + 'gpufault_source.go#GPUFaultStore.Get', label='fault signal', label_at=(256, 688))
    d.edge('h4', [d.L(nh), d.R(sc)], 'ctrl', 'nh', 'scr', CTL + 'gpufault_source.go#GPUFaultSource.Tick', label='node name', label_at=(512, 688))
    d.edge('h5', [d.L(pv), d.R(nh)], 'ctrl', 'prov', 'nh', CTL + 'nodehealth_provision.go#NodeHealthProvisioner.Reconcile', label='create', label_at=(768, 688))
    d.edge('h6', [d.U(kl), d.T(pv)], 'ctrl', 'kl', 'prov', CTL + 'nodehealth_provision.go#hasGPU', label='GPU capacity', label_at=(X[3] + 34, 560), label_anchor='start')

    d.group('kq', 1064, 592, 512, 192, 'Kueue', 'k8s:config/kueue-controller/manifests.yaml#Deployment/kueue-controller-manager', stroke=INK, dash='6 4', rx=8)
    cq = d.node('cq', X[4], y3, 'quota', ['ClusterQueue'], CTL + 'kueue_quota.go#applyClusterQueueSpec', owner='kq')
    rf = d.node('rf', X[5], y3, 'crd', ['ResourceFlavor'], ['k8s:config/kueue/resourceflavor.yaml#ResourceFlavor/gpu', 'path:config/kueue-controller/kustomization.yaml'], owner='kq')
    d.edge('k1', [d.R(cq), d.L(rf)], 'assoc', 'cq', 'rf', CTL + 'kueue_quota.go#applyClusterQueueSpec', label='uses', label_at=(1280, 688))
    d.edge('k2', [d.T(cq), d.U(pd)], 'ctrl', 'cq', 'pod', 'crd:MLTrainingJob#spec.queue', label='admit', label_at=(X[4] + 34, 560), label_anchor='start')
    d.edge('k3', [d.T(rf), d.U(lb)], 'ctrl', 'rf', 'label', 'text:config/kueue-controller/kustomization.yaml#platform.lkhun9311.github.io/train: "true"', label='node label', label_at=(X[5] + 34, 560), label_anchor='start')
    return d
