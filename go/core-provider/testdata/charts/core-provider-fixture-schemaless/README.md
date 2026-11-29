# core-provider-fixture-schemaless

A TEST FIXTURE for core-provider's values-schema inference (core-provider#568). It is not a product
chart, it is never released with core-provider, and nothing should install it for its own sake.

## Why it has no values.schema.json

On purpose. A CompositionDefinition whose chart ships no `values.schema.json` is
`Ready=False/ValuesSchemaMissing` unless it opts in with the annotation
`krateo.io/values-schema: "infer"` (`internal/tools/chart/specschema.go`, `ValuesSchemaAnnotation`).
This chart exists to exercise that path: the spec schema is inferred from `values.yaml`, the portal
shows the inferred-schema marker/banner, and `SchemaFullyEnforced` is never True. `values.yaml` has a
string, an integer, a boolean, a nested object, a list of strings and a null, each commented, so the
generated CRD stays small and the inference readable.

The only template renders one ConfigMap in the release namespace: no workload, webhook, RBAC,
cluster-scoped object, `lookup` or hook, so it is inert if instantiated by accident.

## Where it lives and how it is published

Source: `go/core-provider/testdata/charts/core-provider-fixture-schemaless/`, outside `helm/`, so the
release workflows (`chart_root: helm`) never publish it. The core-provider inference tests package
this same directory in-test (no network).

Published by hand with `.github/workflows/publish-fixture-chart.yaml` (workflow_dispatch, dry run by
default, refuses to overwrite a version whose content differs):

    oci://ghcr.io/krateo-platformops/test-charts/core-provider-fixture-schemaless:0.1.0
