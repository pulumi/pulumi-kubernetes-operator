# Pulumi Kubernetes Operator CRDs - Helm Chart

![Version: 2.10.1](https://img.shields.io/badge/Version-2.10.1-informational?style=for-the-badge) ![Type: application](https://img.shields.io/badge/Type-application-informational?style=for-the-badge) ![AppVersion: v2.10.1](https://img.shields.io/badge/AppVersion-v2.10.1-informational?style=for-the-badge)

## Description 📜

The CustomResourceDefinitions of the Pulumi Kubernetes Operator, as a chart of their own so that Helm upgrades them

Helm installs the CRDs in the `crds/` directory of the [operator chart](../pulumi-operator) once and never upgrades them. This chart ships the same CRDs as regular templates, so `helm upgrade` keeps them in sync with the operator. Install it in the same version as the operator chart, and install the operator chart with `--skip-crds`.

The chart requires Helm 3.7 or later. On Helm 4, `--skip-crds` on the operator chart is required, not optional: without it Helm 4 re-applies the operator chart's `crds/` over the existing CRDs and removes this chart's labels and annotations from them.

## Usage (via OCI Registry)

```bash
helm install --create-namespace -n pulumi-kubernetes-operator pulumi-kubernetes-operator-crds \
    oci://ghcr.io/pulumi/helm-charts/pulumi-kubernetes-operator-crds --version 2.10.1
helm install -n pulumi-kubernetes-operator pulumi-kubernetes-operator \
    oci://ghcr.io/pulumi/helm-charts/pulumi-kubernetes-operator --version 2.10.1 --skip-crds
```

To upgrade, upgrade this chart first, then the operator chart with `--skip-crds`.

### Adopting existing CRDs

On a cluster that already has the CRDs, installed by the operator chart or applied by hand, Helm refuses to install this chart because the CRDs belong to no release. Helm 3.17 and later adopt them with `--take-ownership`:

```bash
helm install -n pulumi-kubernetes-operator pulumi-kubernetes-operator-crds \
    oci://ghcr.io/pulumi/helm-charts/pulumi-kubernetes-operator-crds --version 2.10.1 --take-ownership
```

If the CRDs were applied server-side by another field manager, e.g. with `kubectl apply --server-side`, Helm 4 fails with a conflict with that manager, because it applies server-side as well. Add `--force-conflicts` to take the fields over. Helm 3 does not need it.

### Uninstalling the Chart 🗑️

With `crds.keep: true`, the default, `helm uninstall` leaves the CRDs in place. Deleting a CRD deletes every custom resource of its kind in the cluster, so delete the CRDs by hand only after all of those are gone.

## Values

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| crds.annotations | object | `{}` | Additional annotations for the CRDs |
| crds.keep | bool | `true` | Keep the CRDs when the release is uninstalled. Deleting a CRD deletes every custom resource of its kind |
| crds.labels | object | `{}` | Additional labels for the CRDs |

## License ⚖️

Apache License, Version 2.0

## Source Code

* <https://github.com/pulumi/pulumi-kubernetes-operator>

## Maintainers

| Name | Email | Url |
| ---- | ------ | --- |
| Bryce Lampe | <bryce@pulumi.com> |  |
| dirien | <engin@pulumi.com> |  |
| Eron Wright | <eron@pulumi.com> |  |
