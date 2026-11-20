# Cluster Autoscaler provider for Cluster API

This provider runs [Cluster Autoscaler](https://github.com/kubernetes-sigs/cluster-autoscaler) with [Cluster API](https://cluster-api.sigs.k8s.io/). It adds machines when Pods cannot be scheduled and removes unneeded machines through Cluster API resources.

## Status

Build and publish your own container image before deploying this provider. The chart in this repository also supports other cloud providers; its default image is the upstream Cluster Autoscaler image, **not** this provider's image. Override `cloudProvider`, `image.repository`, and `image.tag` as shown below.

Use a Cluster Autoscaler release that matches your cluster's Kubernetes minor version. This repository currently depends on the Kubernetes 1.37 and Cluster Autoscaler 1.37 libraries; those dependency versions are not a claim of tested cluster compatibility. Do not run another autoscaler against the same node groups. Force deletion that bypasses node group limits is not implemented.

## Build and test

Use Go 1.26 or later, Git, and Make. Race-enabled tests also need a C toolchain. Helm is needed to render the chart.

```sh
make build
make test-ci UNIT_TEST_PACKAGES='. ./pkg/cloudprovider/... ./pkg/version/...'
```

`make build` writes `cluster-autoscaler-provider-capi-<arch>` for Linux by default. The explicit `UNIT_TEST_PACKAGES` override is needed because the Makefile's current defaults omit the `pkg/` prefix. Local unit tests do not require a Kubernetes cluster.

With Docker and buildx available, build an image locally:

```sh
make make-image GOARCH=amd64 REGISTRY=YOUR_REGISTRY TAG=YOUR_TAG
```

This loads `YOUR_REGISTRY/cluster-autoscaler-provider-capi-amd64:YOUR_TAG` into your Docker daemon; it does **not** publish the image. Make the image available to your cluster before installation, and use the matching architecture in the image repository below.

## Install

The example below runs the autoscaler in a cluster that is both the Cluster API management cluster and the workload cluster (`clusterAPIMode=incluster-incluster`, the chart default). The service account needs permission to watch workload Pods and Nodes and to read and scale Cluster API resources. See the [Cluster API provider guide](pkg/cloudprovider/clusterapi/README.md) for separate-cluster kubeconfigs, required permissions, and other deployment layouts.

Annotate each scalable MachineDeployment, MachineSet, or supported MachinePool with minimum and maximum sizes. For example:

```yaml
metadata:
  annotations:
    cluster.x-k8s.io/cluster-api-autoscaler-node-group-min-size: "1"
    cluster.x-k8s.io/cluster-api-autoscaler-node-group-max-size: "5"
```

With your Cluster API resources in the `default` namespace, render the chart from the repository root:

```sh
helm template cluster-autoscaler charts/cluster-autoscaler \
  --namespace kube-system \
  --set cloudProvider=clusterapi \
  --set autoDiscovery.namespace=default \
  --set-string image.repository=YOUR_REGISTRY/cluster-autoscaler-provider-capi-amd64 \
  --set-string image.tag=YOUR_TAG
```

Check that the rendered Deployment runs `/cluster-autoscaler-provider-capi` with `--cloud-provider=clusterapi` and `--node-group-auto-discovery=clusterapi:namespace=default`. After making the image available to the cluster, install it:

```sh
helm upgrade --install cluster-autoscaler charts/cluster-autoscaler \
  --namespace kube-system \
  --set cloudProvider=clusterapi \
  --set autoDiscovery.namespace=default \
  --set-string image.repository=YOUR_REGISTRY/cluster-autoscaler-provider-capi-amd64 \
  --set-string image.tag=YOUR_TAG \
  --wait
```

Replace `YOUR_REGISTRY` and `YOUR_TAG` in both commands, and choose the namespace where your scalable Cluster API resources live. If you enable CapacityBuffer, CapacityQuota, or ProvisioningRequest features, install their CRDs separately from the [matching upstream autoscaler APIs](https://github.com/kubernetes/autoscaler/tree/157f7565d9b6/cluster-autoscaler/apis/config/crd); this repository no longer carries local CRD manifests.

## Code and docs

The provider keeps the Go module path `k8s.io/autoscaler/cluster-autoscaler` and imports the provider-agnostic core from `sigs.k8s.io/cluster-autoscaler`. Its API types and generated clients come from the published `k8s.io/autoscaler/cluster-autoscaler/apis` module rather than a local `apis/` directory.

| Path | Contents |
| --- | --- |
| [main.go](main.go) | Application entry point and provider registration |
| [pkg/cloudprovider/clusterapi](pkg/cloudprovider/clusterapi) | Cluster API provider implementation and [configuration guide](pkg/cloudprovider/clusterapi/README.md) |
| [pkg/version](pkg/version) | Build version |
| [charts/cluster-autoscaler](charts/cluster-autoscaler) | Multi-provider Helm chart; use the CAPI image and values above |
| [hack](hack) | Development scripts |

## Contribute and get help

For Cluster API configuration and troubleshooting, start with the [provider guide](pkg/cloudprovider/clusterapi/README.md) and the [chart guide](charts/cluster-autoscaler/README.md). For issues with this provider, use the [repository issue tracker](https://github.com/LucasAndFlores/cluster-autoscaler-provider-cluster-api/issues).
