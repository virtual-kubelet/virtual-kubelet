---
title: Usage
description: Run a Virtual Kubelet either on or external to a Kubernetes cluster
weight: 2
---

You can run Virtual Kubelet either [on](#on-k8s) or [external](#external-k8s) to a Kubernetes cluster using the [`virtual-kubelet`](#virtual-kubelet-cli) command-line tool.

> For `virtual-kubelet` installation instructions, see the [Setup](../setup) guide.

## External to a Kubernetes cluster {#external-k8s}

To run Virtual Kubelet external to a Kubernetes cluster (not on the Kubernetes cluster you are connecting it to), run the [`virtual-kubelet`](#virtual-kubelet-cli) binary with your chosen [provider](../providers). Here's an example:

```bash
virtual-kubelet --provider aws
```

Once Virtual Kubelet is deployed, run `kubectl get nodes` and you should see a `virtual-kubelet` node (unless you've named it something else using the [`--nodename`](#virtual-kubelet-cli) flag).

<!-- The CLI docs are generated using the shortcode in layouts/shortcodes/cli.html
and the YAML config in data/cli.yaml
-->
{{< cli >}}

## On a Kubernetes cluster {#on-k8s}

It's possible to run the Virtual Kubelet as a Kubernetes Pod in a [kind](https://kind.sigs.k8s.io/), [Minikube](https://minikube.sigs.k8s.io/) or [Docker Desktop](https://docs.docker.com/desktop/features/kubernetes/) Kubernetes cluster.

> At this time, automation of this deployment is supported only for the [`mock`](https://github.com/virtual-kubelet/virtual-kubelet/tree/master/cmd/virtual-kubelet/internal/provider/mock) provider.

In order to deploy the Virtual Kubelet, you need to install [Skaffold](https://skaffold.dev/), a Kubernetes development tool. You also need to make sure that your current [kubectl context](https://kubernetes.io/docs/tasks/access-application-cluster/configure-access-multiple-clusters/) is a kind context (`kind-<cluster name>`), `minikube`, `docker-desktop` or `docker-for-desktop` (depending on which Kubernetes platform you're using).

First, clone the Virtual Kubelet repository:

```bash
git clone https://github.com/virtual-kubelet/virtual-kubelet
cd virtual-kubelet
```

Then:

```bash
make skaffold
```

By default, this will run Skaffold in [development mode](https://github.com/GoogleContainerTools/skaffold#a-glance-at-skaffold-workflow-and-architecture), which will make Skaffold watch [`hack/skaffold/virtual-kubelet/Dockerfile`](https://github.com/virtual-kubelet/virtual-kubelet/blob/master/hack/skaffold/virtual-kubelet/Dockerfile) and its dependencies for changes and re-deploy the Virtual Kubelet when changes happen. It will also make Skaffold stream logs from the Virtual Kubelet Pod.

Alternatively, you can run Skaffold outside of development mode—if you aren't concerned about continuous deployment and log streaming—by running:

```bash
make skaffold MODE=run
```

This will build and deploy the Virtual Kubelet and return.

