package main

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const asMainEnv = "CORE_PROVIDER_TEST_RUN_MAIN"

func init() {
	// Re-exec hook: run the real main() in a child process, so the test sees exactly what the shipped
	// binary does for `manager crdcheck ...` (exit code, streams) and can prove no manager started.
	if os.Getenv(asMainEnv) == "1" {
		os.Args = append([]string{"manager"}, strings.Fields(os.Getenv(asMainEnv+"_ARGS"))...)
		main()
		os.Exit(99) // main always exits
	}
}

func runMain(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	// No kubeconfig and no cluster: the subcommand must not need either (and must not look).
	cmd.Env = []string{asMainEnv + "=1", asMainEnv + "_ARGS=" + strings.Join(args, " "), "KUBECONFIG=" + filepath.Join(t.TempDir(), "absent"), "HOME=" + t.TempDir()}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return code, out.String(), errb.String()
}

func TestMainDispatchesCrdcheckWithoutTheManager(t *testing.T) {
	chart := filepath.Join("internal", "tools", "crdcheck", "testdata")
	for name, tc := range map[string]struct {
		args []string
		code int
	}{
		"valid":     {[]string{"crdcheck", "--chart", filepath.Join(chart, "valid")}, 0},
		"over cost": {[]string{"crdcheck", "--chart", filepath.Join(chart, "unbounded")}, 1},
		"no schema": {[]string{"crdcheck", "--chart", filepath.Join(chart, "noschema")}, 2},
		"no chart":  {[]string{"crdcheck"}, 2},
	} {
		code, out, errOut := runMain(t, tc.args...)
		if code != tc.code {
			t.Errorf("%s: exit %d, want %d\nstdout: %s\nstderr: %s", name, code, tc.code, out, errOut)
		}
		// The manager's own startup output / kubeconfig errors must be absent.
		if all := out + errOut; strings.Contains(all, "unable to") || strings.Contains(all, "controller-runtime") {
			t.Errorf("%s: the manager path ran:\n%s", name, all)
		}
	}
}

func TestRunSubcommand(t *testing.T) {
	var o, e bytes.Buffer
	if _, handled := runSubcommand(nil, &o, &e); handled {
		t.Error("no arguments must not be handled")
	}
	if _, handled := runSubcommand([]string{"--debug"}, &o, &e); handled {
		t.Error("a manager flag must not be handled")
	}
	if code, handled := runSubcommand([]string{"crdcheck", "--help"}, &o, &e); !handled || code != 0 {
		t.Errorf("crdcheck --help: handled=%v code=%d", handled, code)
	}
}

// main() offers the subcommand before run(), which defines and parses the manager's flags and sets up
// the manager: pinned on the source, so moving the call below run() fails.
func TestMainChecksSubcommandsBeforeRun(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "main.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var sub, run token.Pos
	for _, d := range f.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Name.Name != "main" {
			continue
		}
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			if c, ok := n.(*ast.CallExpr); ok {
				if id, ok := c.Fun.(*ast.Ident); ok {
					switch id.Name {
					case "runSubcommand":
						sub = c.Pos()
					case "run":
						run = c.Pos()
					}
				}
			}
			return true
		})
	}
	if !sub.IsValid() || !run.IsValid() || sub > run {
		t.Fatalf("main must call runSubcommand (%v) before run (%v)", sub, run)
	}
}
