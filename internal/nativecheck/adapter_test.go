// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
)

func TestExplicitPackageProof(t *testing.T) {
	const pkg = conformancePackage + "/ql"
	const test = "TestDiskCrashRecoveryReopenAndRollback"
	args := []string{"package", "./ql", test, test + "/before_commit"}
	for _, tc := range []struct {
		name, pkg, childResult string
		expectPass             bool
	}{
		{"complete", pkg, "pass", true},
		{"matching names in another package", conformancePackage + "/another", "pass", false},
		{"child missing", pkg, "", false},
		{"child skipped", pkg, "skip", false},
		{"child failed", pkg, "fail", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stream strings.Builder
			encoder := json.NewEncoder(&stream)
			for _, event := range []testEvent{
				{Package: tc.pkg, Test: test + "/before_commit", Action: tc.childResult},
				{Package: tc.pkg, Test: test, Action: "pass"},
				{Package: tc.pkg, Action: "pass"},
			} {
				if event.Action != "" {
					if err := encoder.Encode(event); err != nil {
						t.Fatal(err)
					}
				}
			}
			err := verify(args, strings.NewReader(stream.String()), io.Discard, strings.NewReplacer())
			if (err == nil) != tc.expectPass {
				t.Fatalf("conformance outcome: %v", err)
			}
		})
	}
	for _, args := range [][]string{
		{"package", "./ql"}, {"package", "../outside", test}, {"package", "./.", test},
		{"package", "./ql", test, test}, {"package", "./ql", ""},
	} {
		if _, err := selectSuite(args); err == nil {
			t.Errorf("accepted incomplete or ambiguous suite %q", args)
		}
	}
}

func TestAdapterWorkflowRequiresEveryFixture(t *testing.T) {
	const workflow = "../../.github/workflows/adapter-conformance.yml"
	var spec struct {
		Env  map[string]string
		Jobs map[string]struct {
			If          string
			Environment string
			Strategy    struct {
				Matrix struct {
					Engine  []string
					Include []struct{ Engine, Package, Test string }
				}
			}
			Steps []struct {
				Run, Uses string
				With      map[string]string
			}
		}
	}
	raw, err := os.ReadFile(workflow)
	if err != nil {
		t.Fatal(err)
	}
	if err = yaml.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	if spec.Env["GOTOOLCHAIN"] == "local" {
		t.Fatal("setup-go would ignore the toolchain directive in go.mod")
	}
	job := spec.Jobs["disposable"]
	required := strings.Fields("cassandra clickhouse cockroachdb cratedb firebird mongodb neo4j ql rqlite scylladb spanner-emulator sqlcipher yugabytedb")
	slices.Sort(job.Strategy.Matrix.Engine)
	if !slices.Equal(job.Strategy.Matrix.Engine, required) {
		t.Fatalf("disposable adapter matrix = %v", job.Strategy.Matrix.Engine)
	}
	for _, engine := range required {
		name := filepath.Join("..", "..", ".github", "scripts", "adapter-fixtures", engine+".sh")
		if _, err := os.Stat(name); err != nil {
			t.Error(err)
		}
	}
	for _, id := range []string{"disposable", "managed", "spanner"} {
		job := spec.Jobs[id]
		checkedSHA := false
		checkedTest := false
		checkedGo := false
		for _, step := range job.Steps {
			checkedSHA = checkedSHA || (strings.HasPrefix(step.Uses, "actions/checkout@") &&
				step.With["ref"] == "${{ github.sha }}" && step.With["persist-credentials"] == "false")
			checkedTest = checkedTest || strings.Contains(step.Run, "adapter-conformance.sh")
			checkedGo = checkedGo || (strings.HasPrefix(step.Uses, "actions/setup-go@") && step.With["go-version-file"] == "go.mod")
		}
		if !strings.Contains(job.If, "github.ref == 'refs/heads/main'") || !checkedSHA || !checkedGo || !checkedTest {
			t.Fatalf("job %s lost the reviewed source or conformance command", id)
		}
		if id != "disposable" && (!strings.Contains(job.If, "workflow_dispatch") || job.Environment == "") {
			t.Fatalf("managed job %s lost its environment or explicit dispatch", id)
		}
	}
	managed := spec.Jobs["managed"].Strategy.Matrix.Include
	if len(managed) != 2 || managed[0].Package != "./redshift" || managed[0].Test != "TestManagedRedshiftConformance" ||
		managed[1].Package != "./clickhouse" || managed[1].Test != "TestManagedClickHouseCloudConformance" {
		t.Fatalf("managed run has unexpected targets %v", managed)
	}
}
