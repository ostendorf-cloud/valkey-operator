# Changelog

## v0.1.0 (2026-12-09)

### Features

- **chart:** add the operator Helm chart ([#52](https://github.com/ostendorf-cloud/valkey-operator/pull/52))
- **controller:** add the ValkeyUser controller ([#53](https://github.com/ostendorf-cloud/valkey-operator/pull/53))
- **network:** add an optional NetworkPolicy per instance ([#51](https://github.com/ostendorf-cloud/valkey-operator/pull/51))
- **controller:** add the ValkeyCluster reconciler ([#46](https://github.com/ostendorf-cloud/valkey-operator/pull/46))
- **image:** build, publish and sign the operator image ([#43](https://github.com/ostendorf-cloud/valkey-operator/pull/43))
- **controller:** add the ValkeySentinel reconciler ([#41](https://github.com/ostendorf-cloud/valkey-operator/pull/41))
- **controller:** port the shared steps and the standalone controller ([#7](https://github.com/ostendorf-cloud/valkey-operator/pull/7))
- **client:** port the Valkey admin client ([#6](https://github.com/ostendorf-cloud/valkey-operator/pull/6))
- **valkey:** port the domain package ([#5](https://github.com/ostendorf-cloud/valkey-operator/pull/5))
- **api:** port the v1alpha1 types and generate the CRDs ([#3](https://github.com/ostendorf-cloud/valkey-operator/pull/3))

### Bug Fixes

- **deps:** update kubernetes monorepo to v0.37.4 (#81)
- **deps:** update k8s.io/utils digest to 0fdc4ec (#80)
- **deps:** update module github.com/onsi/ginkgo/v2 to v2.36.0 (#75)
- **deps:** update module github.com/onsi/gomega to v1.45.0 (#76)
- **deps:** update module github.com/onsi/ginkgo/v2 to v2.35.0 (#35)
- **controller:** name the check that holds a sentinel not Ready ([#66](https://github.com/ostendorf-cloud/valkey-operator/pull/66))
- **controller:** name the wait for fail when a scale in loses a majority ([#65](https://github.com/ostendorf-cloud/valkey-operator/pull/65))
- **valkey:** keep the password out of sentinel and ACL user output (#62)
- **mise:** lock the chart tools (#58)
- **controller:** harden sentinel failover edge cases ([#50](https://github.com/ostendorf-cloud/valkey-operator/pull/50))
- **controller:** narrow the Secret cache and redact credentials ([#45](https://github.com/ostendorf-cloud/valkey-operator/pull/45))
- **backup:** scope pruning to own objects and handle public CAs ([#44](https://github.com/ostendorf-cloud/valkey-operator/pull/44))
- **metrics:** give the exporter the password and TLS material ([#38](https://github.com/ostendorf-cloud/valkey-operator/pull/38))
- **rbac:** complete the markers and generate config/rbac ([#36](https://github.com/ostendorf-cloud/valkey-operator/pull/36))
- **deps:** update module sigs.k8s.io/controller-runtime to v0.25.3 (#34)
- **deps:** update k8s.io/utils digest to 229abab (#17)
- **deps:** update module github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring to v0.95.2 (#14)
- **deps:** update k8s.io/utils digest to ca04ba5 (#8)
- **deps:** update module github.com/valkey-io/valkey-go to v1.0.80 (#12)
- **deps:** update module github.com/cert-manager/cert-manager to v1.21.3 (#11)
- **deps:** update kubernetes monorepo to v0.37.3 (#9)
