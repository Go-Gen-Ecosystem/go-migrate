#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail

[[ $(git rev-parse HEAD) == "${GOMIGRATE_NATIVE_SOURCE_SHA:?Missing source SHA}" ]]
git diff --quiet HEAD --
case "${TEST_PACKAGE:?Missing managed package}/${TEST_NAME:?Missing managed test}" in
  ./redshift/TestManagedRedshiftConformance|./clickhouse/TestManagedClickHouseCloudConformance|./spanner/TestManagedSpannerConformance) ;;
  *) echo 'Unknown managed conformance test.' >&2; exit 2 ;;
esac

go test -json -race -count=1 -timeout=12m -run "^${TEST_NAME}\$" "$TEST_PACKAGE" 2>&1 |
  go run ./internal/nativecheck package "$TEST_PACKAGE" "$TEST_NAME"
printf 'Passed managed **%s** at %s.\n' "$TEST_NAME" "$GOMIGRATE_NATIVE_SOURCE_SHA" >> "${GITHUB_STEP_SUMMARY:-/dev/null}"
