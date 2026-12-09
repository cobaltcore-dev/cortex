<!--
SPDX-FileCopyrightText: Copyright SAP SE
SPDX-License-Identifier: Apache-2.0
-->

# Integration tests

Cross-package workflow tests live here, grouped by domain and using external
test packages such as `nova_test` and `commitments_test`. They exercise real
scheduling pipelines, controllers, and HTTP APIs together with fake Kubernetes
clients and VM sources; no external services are required.

Keep unit and single-component tests beside the implementation they test.
Keep integration fixtures with their suites: production code and colocated unit
tests must not import integration test helpers. Use constructors and exported
entrypoints rather than exposing individual algorithm stages for tests.

Run tests from the repository root:

- `make test` runs all tests, including these suites.
- `make test-unit` runs colocated unit and component tests only.
- `make test-integration` runs these workflow suites only.
- `go test -race -count=2 ./tests/integration/...` checks races and repeatability.

These packages share the root Go module and have no integration build tags, so
`go test ./...`, linting, and the CI coverage command include them automatically.
