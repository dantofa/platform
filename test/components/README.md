# Component fixtures

Two minimal components for the `dctl component` e2e (`just components-e2e`, run by
the `local` workflow): `fixture-b` requires `fixture-a`, which requires the
platform's `kro` layer and takes one setting. Each applies a namespace and a
ConfigMap, so installing, substituting and pruning are all observable.

`spec.source.revision` is a placeholder: the e2e copies each bundle and writes a
revision in, the way a component's flake writes `self.rev`. `spec.source.path`
places the bundle inside this repository, which is what a git (DOKS) install would
need; on kind only the bundle's own `flux/` tree is published.
