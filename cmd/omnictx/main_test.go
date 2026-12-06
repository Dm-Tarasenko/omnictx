package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"omnictx/internal/config"
)

func TestParseRenderArgsUnsetFlagsAreNil(t *testing.T) {
	flags, showVersion, showHelp, ok := parseRenderArgs(nil)
	if !ok {
		t.Fatal("parse should succeed on empty args")
	}
	if showVersion {
		t.Error("version should be false by default")
	}
	if showHelp {
		t.Error("help should be false by default")
	}
	if flags.Shell != nil {
		t.Errorf("no flags set, Shell should be nil: %+v", flags)
	}
}

func TestParseRenderArgsShell(t *testing.T) {
	flags, _, _, ok := parseRenderArgs([]string{"--shell", "bash"})
	if !ok {
		t.Fatal("parse should succeed")
	}
	if flags.Shell == nil || *flags.Shell != "bash" {
		t.Errorf("shell = %v", flags.Shell)
	}
}

func TestParseRenderArgsUnknownFlagRejected(t *testing.T) {
	_, _, _, ok := parseRenderArgs([]string{"--segments", "cloud,kube"})
	if ok {
		t.Fatal("removed flag --segments must be rejected (protects the prompt)")
	}
}

func TestParseRenderArgsVersion(t *testing.T) {
	_, showVersion, _, ok := parseRenderArgs([]string{"--version"})
	if !ok || !showVersion {
		t.Fatalf("expected version=true ok=true, got version=%v ok=%v", showVersion, ok)
	}
}

func TestParseRenderArgsBadFlag(t *testing.T) {
	_, _, _, ok := parseRenderArgs([]string{"--definitely-not-a-flag"})
	if ok {
		t.Fatal("parse of an unknown flag must report ok=false so the prompt is protected")
	}
}

// toggle/enable/disable are not subcommands: like any unrecognized word they
// fall through to render mode, which parses them as harmless positional args
// (ok=true, nothing set) and never writes anything — so `omnictx toggle` can
// never flip the persisted enabled state.
func TestParseRenderArgsRemovedWordsFallThroughToRender(t *testing.T) {
	for _, word := range []string{"toggle", "enable", "disable"} {
		flags, showVersion, showHelp, ok := parseRenderArgs([]string{word})
		if !ok || showVersion || showHelp || flags.Shell != nil {
			t.Errorf("%s: want plain render fall-through, got ok=%v version=%v help=%v flags=%+v",
				word, ok, showVersion, showHelp, flags)
		}
	}
}

// --help / -h must be reported as a clean help request (ok=true, showHelp=true),
// not as a parse error, so the caller can print usage and exit 0.
func TestParseRenderArgsHelp(t *testing.T) {
	for _, arg := range []string{"--help", "-h"} {
		_, _, showHelp, ok := parseRenderArgs([]string{arg})
		if !ok || !showHelp {
			t.Fatalf("%s: expected ok=true showHelp=true, got ok=%v showHelp=%v", arg, ok, showHelp)
		}
	}
}

func TestUsageContainsSections(t *testing.T) {
	var sb strings.Builder
	printUsage(&sb)
	out := sb.String()

	for _, want := range []string{
		"omnictx —",                   // one-line description
		"Usage:",                      // usage section
		`eval "$(omnictx init bash)"`, // quick example
		"Subcommands:",                // subcommands section
		"init <bash|zsh>",             // init subcommand
		"on / off",                    // global on/off
		"persist",                     // describes what on/off does
		"config file",                 // mentions config file
		"Flags:",                      // flags section
		"-h, --help",                  // help flag
	} {
		if !strings.Contains(out, want) {
			t.Errorf("usage missing %q\n---\n%s", want, out)
		}
	}

	for _, bad := range []string{"--cloud ", "--segments ", "--separator ", "--enabled", "--debug", "--config "} {
		if strings.Contains(out, bad) {
			t.Errorf("usage should not mention removed flag %q\n%s", bad, out)
		}
	}
}

// The cloud subcommand must be listed under Subcommands with its allowed values.
func TestUsageListsCloudSubcommand(t *testing.T) {
	var sb strings.Builder
	printUsage(&sb)
	out := sb.String()

	for _, want := range []string{
		"cloud [azure|aws|gcp|auto|none|on|off]",
		"cloud [azure|aws|gcp] list",
		"cloud <azure|aws|gcp> <account>",
		"cloud aws region [<region>|auto]",
		"AWS_PROFILE",   // the manual-export session pin is worth calling out
		"OMNICTX_CLOUD", // the per-session override is worth calling out
	} {
		if !strings.Contains(out, want) {
			t.Errorf("usage missing %q\n---\n%s", want, out)
		}
	}
}

// The top-level provider commands must be listed under Subcommands as the
// primary forms, with the cloud spellings noted as aliases.
func TestUsageListsProviderCommands(t *testing.T) {
	var sb strings.Builder
	printUsage(&sb)
	out := sb.String()

	for _, want := range []string{
		"aws|azure|gcp [<account>|list]",
		"aws region [<region>|auto]",
		"aliases",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("usage missing %q\n---\n%s", want, out)
		}
	}
}

// The kube subcommand must be listed under Subcommands.
func TestUsageListsKubeSubcommand(t *testing.T) {
	var sb strings.Builder
	printUsage(&sb)
	out := sb.String()

	for _, want := range []string{
		"kube [<context>|list|on|off]",
		"kubeconfig",
		"OMNICTX_KUBE", // the per-session override is worth calling out
	} {
		if !strings.Contains(out, want) {
			t.Errorf("usage missing %q\n---\n%s", want, out)
		}
	}
}

// kindKubeconfig has two contexts (kind-1 current) — the fixture for runKube.
const kindKubeconfig = `# test kubeconfig
apiVersion: v1
kind: Config
current-context: kind-1
contexts:
  - name: kind-1
    context:
      cluster: kind-1
      user: kind-1-user
      namespace: payments
  - name: kind-2
    context:
      cluster: kind-2
      user: kind-2-user
      namespace: staging
`

// kubeTestConfig writes a kubeconfig fixture and points KUBECONFIG at it. It
// also isolates OMNICTX_CONFIG: a successful switch updates the display
// toggles, and that write must never reach the developer's real config.
func kubeTestConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBECONFIG", path)
	t.Setenv("OMNICTX_CONFIG", filepath.Join(t.TempDir(), "config.yaml"))
	return path
}

func TestRunKubeSwitch(t *testing.T) {
	path := kubeTestConfig(t, kindKubeconfig)

	var stdout, stderr strings.Builder
	if code := runKube([]string{"kind-2"}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stderr.String())
	}

	// Exactly one line changed, comments preserved.
	data, _ := os.ReadFile(path)
	want := strings.Replace(kindKubeconfig, "current-context: kind-1", "current-context: kind-2", 1)
	if string(data) != want {
		t.Errorf("kubeconfig after switch:\n%s\nwant:\n%s", data, want)
	}

	// The switch is visible to the read path (and therefore to render).
	stdout.Reset()
	if code := runKube(nil, &stdout, &stderr); code != 0 {
		t.Fatalf("read-back exit code = %d", code)
	}
	if stdout.String() != "kind-2\n" {
		t.Errorf("read-back = %q, want %q", stdout.String(), "kind-2\n")
	}
}

// A kube-context/namespace switch changes kubeconfig state only — it never
// touches omnictx's own config: visibility is controlled exclusively by the
// on/off commands (`omnictx on`, `kube on`, `cloud on`), even under a
// persisted mute.
func TestRunKubeSwitchNeverTouchesDisplayToggles(t *testing.T) {
	t.Run("switch with default toggles does not create the config", func(t *testing.T) {
		kubeTestConfig(t, kindKubeconfig) // isolated OMNICTX_CONFIG, no file
		var stdout, stderr strings.Builder
		if code := runKube([]string{"kind-2"}, &stdout, &stderr); code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stderr.String())
		}
		if _, err := os.ReadFile(os.Getenv("OMNICTX_CONFIG")); err == nil {
			t.Error("context switch must not create/modify the omnictx config")
		}
	})

	t.Run("switch under the mute leaves the config byte-identical", func(t *testing.T) {
		kubeTestConfig(t, kindKubeconfig)
		cfgPath := filepath.Join(t.TempDir(), "config.yaml")
		t.Setenv("OMNICTX_CONFIG", cfgPath)
		orig := "enabled: false\nkube: false\n"
		if err := os.WriteFile(cfgPath, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr strings.Builder
		if code := runKube([]string{"kind-2"}, &stdout, &stderr); code != 0 {
			t.Fatalf("context switch: exit %d (stderr: %s)", code, stderr.String())
		}
		if code := runNamespace([]string{"billing"}, &stdout, &stderr); code != 0 {
			t.Fatalf("namespace switch: exit %d (stderr: %s)", code, stderr.String())
		}
		if data, _ := os.ReadFile(cfgPath); string(data) != orig {
			t.Errorf("switches must not touch the omnictx config:\n%s", data)
		}
	})
}

func TestRunKubeUnknownContext(t *testing.T) {
	path := kubeTestConfig(t, kindKubeconfig)

	var stdout, stderr strings.Builder
	if code := runKube([]string{"kind-3"}, &stdout, &stderr); code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
	for _, want := range []string{"kind-1", "kind-2", `"kind-3"`} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("stderr missing %q:\n%s", want, stderr.String())
		}
	}
	if data, _ := os.ReadFile(path); string(data) != kindKubeconfig {
		t.Errorf("kubeconfig must not be modified on a usage error:\n%s", data)
	}
}

func TestRunKubeList(t *testing.T) {
	kubeTestConfig(t, kindKubeconfig)

	var stdout, stderr strings.Builder
	if code := runKube([]string{"list"}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stderr.String())
	}

	lines := strings.Split(strings.TrimRight(stdout.String(), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("want header + 2 rows, got %d lines:\n%s", len(lines), stdout.String())
	}
	// Header with all columns in order.
	for _, col := range []string{"CURRENT", "NAME", "CLUSTER", "AUTHINFO", "NAMESPACE"} {
		if !strings.Contains(lines[0], col) {
			t.Errorf("header missing %q: %q", col, lines[0])
		}
	}
	// kind-1 is current: its row starts with the * marker, kind-2's does not.
	if !strings.HasPrefix(lines[1], "*") || !strings.Contains(lines[1], "kind-1") {
		t.Errorf("current row = %q, want kind-1 marked with *", lines[1])
	}
	if strings.HasPrefix(lines[2], "*") || !strings.Contains(lines[2], "kind-2") {
		t.Errorf("row = %q, want unmarked kind-2", lines[2])
	}
	// Cluster, user, and namespace columns are populated from the kubeconfig.
	for _, want := range []string{"kind-2", "kind-2-user", "staging"} {
		if !strings.Contains(lines[2], want) {
			t.Errorf("kind-2 row missing %q: %q", want, lines[2])
		}
	}
}

func TestRunKubeListEmptyStaysQuiet(t *testing.T) {
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "missing"))

	var stdout, stderr strings.Builder
	if code := runKube([]string{"list"}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if stdout.String() != "" {
		t.Errorf("no contexts must print nothing (not even a header), got %q", stdout.String())
	}
}

// `list` is reserved: even a context literally named "list" is listed, not
// switched to, and nothing is written.
func TestRunKubeListIsReserved(t *testing.T) {
	cfg := `apiVersion: v1
kind: Config
current-context: kind-1
contexts:
  - name: kind-1
    context:
      cluster: kind-1
  - name: list
    context:
      cluster: sneaky
`
	path := kubeTestConfig(t, cfg)

	var stdout, stderr strings.Builder
	if code := runKube([]string{"list"}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	lines := strings.Split(strings.TrimRight(stdout.String(), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("want header + 2 rows, got %d lines:\n%s", len(lines), stdout.String())
	}
	if !strings.HasPrefix(lines[1], "*") || !strings.Contains(lines[1], "kind-1") {
		t.Errorf("current row = %q, want kind-1 marked with *", lines[1])
	}
	if !strings.Contains(lines[2], "list") || !strings.Contains(lines[2], "sneaky") {
		t.Errorf("row = %q, want the context named list with its cluster", lines[2])
	}
	if data, _ := os.ReadFile(path); string(data) != cfg {
		t.Errorf("kubeconfig must not be modified by the list form:\n%s", data)
	}
}

func TestRunKubeNoArg(t *testing.T) {
	t.Run("prints current context", func(t *testing.T) {
		kubeTestConfig(t, kindKubeconfig)
		var stdout, stderr strings.Builder
		if code := runKube(nil, &stdout, &stderr); code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if stdout.String() != "kind-1\n" {
			t.Errorf("stdout = %q, want %q", stdout.String(), "kind-1\n")
		}
	})
	t.Run("quiet when no kubeconfig", func(t *testing.T) {
		t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "missing"))
		var stdout, stderr strings.Builder
		if code := runKube(nil, &stdout, &stderr); code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if stdout.String() != "" {
			t.Errorf("stdout = %q, want empty", stdout.String())
		}
	})
}

func TestRunKubeTooManyArgs(t *testing.T) {
	kubeTestConfig(t, kindKubeconfig)
	var stdout, stderr strings.Builder
	if code := runKube([]string{"kind-1", "kind-2"}, &stdout, &stderr); code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "usage:") {
		t.Errorf("stderr should show usage:\n%s", stderr.String())
	}
}

// The ns subcommand (alias: namespace) must be listed under Subcommands.
func TestUsageListsNamespaceSubcommand(t *testing.T) {
	var sb strings.Builder
	printUsage(&sb)
	out := sb.String()

	for _, want := range []string{"ns [<name>|list]", "alias: namespace", "queries the cluster via kubectl", "stays offline"} {
		if !strings.Contains(out, want) {
			t.Errorf("usage missing %q\n---\n%s", want, out)
		}
	}
}

func TestRunNamespaceSwitch(t *testing.T) {
	path := kubeTestConfig(t, kindKubeconfig) // kind-1 current, namespace payments

	var stdout, stderr strings.Builder
	if code := runNamespace([]string{"billing"}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stderr.String())
	}

	// Only the active context's namespace changed.
	data, _ := os.ReadFile(path)
	want := strings.Replace(kindKubeconfig, "namespace: payments", "namespace: billing", 1)
	if string(data) != want {
		t.Errorf("kubeconfig after switch:\n%s\nwant:\n%s", data, want)
	}

	// The switch is visible to the read path (and therefore to render).
	stdout.Reset()
	if code := runNamespace(nil, &stdout, &stderr); code != 0 {
		t.Fatalf("read-back exit code = %d", code)
	}
	if stdout.String() != "billing\n" {
		t.Errorf("read-back = %q, want %q", stdout.String(), "billing\n")
	}
}

func TestRunNamespaceNoArg(t *testing.T) {
	t.Run("prints current namespace", func(t *testing.T) {
		kubeTestConfig(t, kindKubeconfig)
		var stdout, stderr strings.Builder
		if code := runNamespace(nil, &stdout, &stderr); code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if stdout.String() != "payments\n" {
			t.Errorf("stdout = %q, want %q", stdout.String(), "payments\n")
		}
	})
	t.Run("quiet when no kubeconfig", func(t *testing.T) {
		t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "missing"))
		var stdout, stderr strings.Builder
		if code := runNamespace(nil, &stdout, &stderr); code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if stdout.String() != "" {
			t.Errorf("stdout = %q, want empty", stdout.String())
		}
	})
}

func TestRunNamespaceInvalidName(t *testing.T) {
	path := kubeTestConfig(t, kindKubeconfig)
	var stdout, stderr strings.Builder
	if code := runNamespace([]string{"Bad_NS"}, &stdout, &stderr); code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "invalid namespace") {
		t.Errorf("stderr should explain the invalid name:\n%s", stderr.String())
	}
	if data, _ := os.ReadFile(path); string(data) != kindKubeconfig {
		t.Errorf("kubeconfig must not be modified on a usage error:\n%s", data)
	}
}

// fakeKubectl installs an executable `kubectl` shell script into a fresh temp
// dir and prepends that dir to PATH, so `ns list` tests stay offline and
// hermetic.
func fakeKubectl(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// `ns list` (for both the `ns` and `namespace` spellings — they share the same
// dispatch) shells out to kubectl and prints the cluster's namespaces; it is a
// subcommand word, never a switch target, so it must never write anything.
func TestRunNamespaceList(t *testing.T) {
	const threeNamespaces = `echo "namespace/default"
echo "namespace/payments"
echo "namespace/staging"
echo "not-a-namespace-line"`

	t.Run("lists namespaces and marks the current one", func(t *testing.T) {
		path := kubeTestConfig(t, kindKubeconfig) // active namespace: payments
		fakeKubectl(t, threeNamespaces)
		var stdout, stderr strings.Builder
		if code := runNamespace([]string{"list"}, &stdout, &stderr); code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stderr.String())
		}
		lines := strings.Split(strings.TrimRight(stdout.String(), "\n"), "\n")
		if len(lines) != 4 { // header + 3 namespaces; the garbage line is skipped
			t.Fatalf("want header + 3 rows, got %d lines:\n%s", len(lines), stdout.String())
		}
		if !strings.HasPrefix(lines[0], "CURRENT") || !strings.Contains(lines[0], "NAME") {
			t.Errorf("header = %q, want CURRENT/NAME", lines[0])
		}
		for _, l := range lines[1:] {
			marked := strings.HasPrefix(l, "*")
			if strings.Contains(l, "payments") != marked {
				t.Errorf("only the payments row must carry the * marker: %q", l)
			}
		}
		if data, _ := os.ReadFile(path); string(data) != kindKubeconfig {
			t.Errorf("kubeconfig must not be modified by ns list:\n%s", data)
		}
	})

	t.Run("marks default when the context sets no namespace", func(t *testing.T) {
		cfg := strings.Replace(kindKubeconfig, "      namespace: payments\n", "", 1)
		kubeTestConfig(t, cfg)
		fakeKubectl(t, threeNamespaces)
		var stdout, stderr strings.Builder
		if code := runNamespace([]string{"list"}, &stdout, &stderr); code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stderr.String())
		}
		for l := range strings.SplitSeq(stdout.String(), "\n") {
			if strings.HasPrefix(l, "*") && !strings.Contains(l, "default") {
				t.Errorf("marker on %q, want the default row", l)
			}
			if strings.Contains(l, "default") && !strings.HasPrefix(l, "*") {
				t.Errorf("default row %q must carry the * marker", l)
			}
		}
	})

	t.Run("kubectl failure passes stderr through and exits 1", func(t *testing.T) {
		path := kubeTestConfig(t, kindKubeconfig)
		fakeKubectl(t, `echo "error: unable to connect to the server" >&2
exit 1`)
		var stdout, stderr strings.Builder
		if code := runNamespace([]string{"list"}, &stdout, &stderr); code != 1 {
			t.Fatalf("exit code = %d, want 1 (stderr: %s)", code, stderr.String())
		}
		for _, want := range []string{"unable to connect", "omnictx:"} {
			if !strings.Contains(stderr.String(), want) {
				t.Errorf("stderr missing %q:\n%s", want, stderr.String())
			}
		}
		if data, _ := os.ReadFile(path); string(data) != kindKubeconfig {
			t.Errorf("kubeconfig must not be modified on kubectl failure:\n%s", data)
		}
	})

	t.Run("kubectl missing from PATH exits 1", func(t *testing.T) {
		path := kubeTestConfig(t, kindKubeconfig)
		t.Setenv("PATH", t.TempDir()) // no kubectl anywhere
		var stdout, stderr strings.Builder
		if code := runNamespace([]string{"list"}, &stdout, &stderr); code != 1 {
			t.Fatalf("exit code = %d, want 1 (stderr: %s)", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "kubectl") {
			t.Errorf("stderr must name kubectl as the missing tool:\n%s", stderr.String())
		}
		if data, _ := os.ReadFile(path); string(data) != kindKubeconfig {
			t.Errorf("kubeconfig must not be modified when kubectl is missing:\n%s", data)
		}
	})

	t.Run("list works without any kubeconfig (marks default)", func(t *testing.T) {
		t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "missing"))
		fakeKubectl(t, threeNamespaces)
		var stdout, stderr strings.Builder
		if code := runNamespace([]string{"list"}, &stdout, &stderr); code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stderr.String())
		}
		if !strings.Contains(stdout.String(), "*") {
			t.Errorf("default row should be marked even without a kubeconfig:\n%s", stdout.String())
		}
	})

	// Only `list` is a subcommand word: ns has no toggle form, so on/off stay
	// ordinary namespace names.
	t.Run("off is an ordinary namespace name", func(t *testing.T) {
		path := kubeTestConfig(t, kindKubeconfig)
		var stdout, stderr strings.Builder
		if code := runNamespace([]string{"off"}, &stdout, &stderr); code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stderr.String())
		}
		data, _ := os.ReadFile(path)
		want := strings.Replace(kindKubeconfig, "namespace: payments", "namespace: off", 1)
		if string(data) != want {
			t.Errorf("kubeconfig after switch:\n%s\nwant:\n%s", data, want)
		}
	})
}

func TestRunNamespaceTooManyArgs(t *testing.T) {
	kubeTestConfig(t, kindKubeconfig)
	var stdout, stderr strings.Builder
	if code := runNamespace([]string{"a", "b"}, &stdout, &stderr); code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "usage:") {
		t.Errorf("stderr should show usage:\n%s", stderr.String())
	}
}

func TestRunNamespaceNoActiveContext(t *testing.T) {
	// A kubeconfig with contexts but no current-context: nothing to switch.
	cfg := `apiVersion: v1
kind: Config
contexts:
  - name: kind-1
    context:
      cluster: kind-1
`
	path := kubeTestConfig(t, cfg)
	var stdout, stderr strings.Builder
	if code := runNamespace([]string{"billing"}, &stdout, &stderr); code != 1 {
		t.Fatalf("exit code = %d, want 1 (stderr: %s)", code, stderr.String())
	}
	if data, _ := os.ReadFile(path); string(data) != cfg {
		t.Errorf("kubeconfig must not be modified:\n%s", data)
	}
}

// pickRecorder is the injected fzf stand-in for the interactive-arm tests: it
// records the items and header it was offered and returns a fixed result.
type pickRecorder struct {
	sel    string
	ok     bool
	err    error
	called bool
	items  []string
	header string
}

func (p *pickRecorder) pick(items []string, header string) (string, bool, error) {
	p.called = true
	p.items = items
	p.header = header
	return p.sel, p.ok, p.err
}

// The interactive no-argument arm of `kube`: the (injected) picker drives the
// same switch path as `kube <context>`; cancel and fzf failure never write;
// the non-interactive value keeps today's print byte-identical.
func TestRunKubeInteractivePick(t *testing.T) {
	t.Run("selection switches the context via the switch path", func(t *testing.T) {
		path := kubeTestConfig(t, kindKubeconfig)
		p := &pickRecorder{sel: "kind-2", ok: true}
		var stdout, stderr strings.Builder
		if code := runKubeWith(nil, &stdout, &stderr, p.pick); code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stderr.String())
		}
		data, _ := os.ReadFile(path)
		want := strings.Replace(kindKubeconfig, "current-context: kind-1", "current-context: kind-2", 1)
		if string(data) != want {
			t.Errorf("kubeconfig after picker switch:\n%s\nwant:\n%s", data, want)
		}
		if stdout.String() != "" {
			t.Errorf("switch success must be silent, got %q", stdout.String())
		}
		if got := strings.Join(p.items, ","); got != "kind-1,kind-2" {
			t.Errorf("picker items = %q, want the kube list names in order", got)
		}
		if !strings.Contains(p.header, "kind-1") {
			t.Errorf("header %q should name the current context", p.header)
		}
	})

	t.Run("current context leads the item list", func(t *testing.T) {
		// With kind-2 current, fzf's default highlight (the first stdin line)
		// must be kind-2: Enter with no query keeps the active context.
		kubeTestConfig(t, strings.Replace(kindKubeconfig, "current-context: kind-1", "current-context: kind-2", 1))
		p := &pickRecorder{ok: false}
		var stdout, stderr strings.Builder
		if code := runKubeWith(nil, &stdout, &stderr, p.pick); code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if got := strings.Join(p.items, ","); got != "kind-2,kind-1" {
			t.Errorf("picker items = %q, want the current context first", got)
		}
	})

	t.Run("cancel writes nothing", func(t *testing.T) {
		path := kubeTestConfig(t, kindKubeconfig)
		var stdout, stderr strings.Builder
		p := &pickRecorder{ok: false}
		if code := runKubeWith(nil, &stdout, &stderr, p.pick); code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if data, _ := os.ReadFile(path); string(data) != kindKubeconfig {
			t.Errorf("cancel must leave the kubeconfig byte-identical:\n%s", data)
		}
		if stdout.String() != "" {
			t.Errorf("cancel must not print, got %q", stdout.String())
		}
	})

	t.Run("fzf exec failure falls back to the print", func(t *testing.T) {
		path := kubeTestConfig(t, kindKubeconfig)
		var stdout, stderr strings.Builder
		p := &pickRecorder{err: errors.New("fzf vanished")}
		if code := runKubeWith(nil, &stdout, &stderr, p.pick); code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if stdout.String() != "kind-1\n" {
			t.Errorf("stdout = %q, want the current-context print", stdout.String())
		}
		if data, _ := os.ReadFile(path); string(data) != kindKubeconfig {
			t.Errorf("fzf failure must not modify the kubeconfig:\n%s", data)
		}
	})

	t.Run("non-interactive value keeps today's print byte-identical", func(t *testing.T) {
		kubeTestConfig(t, kindKubeconfig)
		var withNil, plain strings.Builder
		var stderr strings.Builder
		if code := runKubeWith(nil, &withNil, &stderr, nil); code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if code := runKube(nil, &plain, &stderr); code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if withNil.String() != "kind-1\n" || withNil.String() != plain.String() {
			t.Errorf("non-interactive print = %q, want %q (runKube: %q)", withNil.String(), "kind-1\n", plain.String())
		}
	})

	t.Run("zero contexts never invoke the picker", func(t *testing.T) {
		t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "missing"))
		var stdout, stderr strings.Builder
		p := &pickRecorder{sel: "kind-1", ok: true}
		if code := runKubeWith(nil, &stdout, &stderr, p.pick); code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if p.called {
			t.Error("picker must not run with zero contexts")
		}
		if stdout.String() != "" {
			t.Errorf("stdout = %q, want empty", stdout.String())
		}
	})

	t.Run("selection under a persisted mute still switches", func(t *testing.T) {
		path := kubeTestConfig(t, kindKubeconfig)
		cfgPath := filepath.Join(t.TempDir(), "config.yaml")
		t.Setenv("OMNICTX_CONFIG", cfgPath)
		orig := "enabled: false\nkube: false\n"
		if err := os.WriteFile(cfgPath, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr strings.Builder
		p := &pickRecorder{sel: "kind-2", ok: true}
		if code := runKubeWith(nil, &stdout, &stderr, p.pick); code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stderr.String())
		}
		data, _ := os.ReadFile(path)
		want := strings.Replace(kindKubeconfig, "current-context: kind-1", "current-context: kind-2", 1)
		if string(data) != want {
			t.Errorf("the switch must happen under the mute:\n%s", data)
		}
		if cfg, _ := os.ReadFile(cfgPath); string(cfg) != orig {
			t.Errorf("picker selection must not touch the enabled/kube toggles:\n%s", cfg)
		}
	})
}

// The interactive no-argument arm of `ns`: the (injected) kubectl fetch and
// picker drive the same switch path as `ns <name>`; every failure degrades to
// the offline print with exit 0 (bare `ns` never fails loudly, unlike `ns
// list`); the non-interactive value never invokes the fetch.
func TestRunNamespaceInteractivePick(t *testing.T) {
	fetchOK := func(names ...string) nsFetchFunc {
		return func(io.Writer) ([]string, error) { return names, nil }
	}

	t.Run("selection rewrites the active context's namespace", func(t *testing.T) {
		path := kubeTestConfig(t, kindKubeconfig) // kind-1 current, namespace payments
		p := &pickRecorder{sel: "staging", ok: true}
		var stdout, stderr strings.Builder
		code := runNamespaceWith(nil, &stdout, &stderr, p.pick, fetchOK("default", "payments", "staging"))
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stderr.String())
		}
		data, _ := os.ReadFile(path)
		want := strings.Replace(kindKubeconfig, "namespace: payments", "namespace: staging", 1)
		if string(data) != want {
			t.Errorf("kubeconfig after picker switch:\n%s\nwant:\n%s", data, want)
		}
		if stdout.String() != "" {
			t.Errorf("switch success must be silent, got %q", stdout.String())
		}
		if got := strings.Join(p.items, ","); got != "payments,default,staging" {
			t.Errorf("picker items = %q, want the fetched namespaces with the active one first", got)
		}
		if !strings.Contains(p.header, "payments") {
			t.Errorf("header %q should name the active namespace", p.header)
		}
	})

	t.Run("cancel writes nothing", func(t *testing.T) {
		path := kubeTestConfig(t, kindKubeconfig)
		var stdout, stderr strings.Builder
		p := &pickRecorder{ok: false}
		code := runNamespaceWith(nil, &stdout, &stderr, p.pick, fetchOK("default"))
		if code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if data, _ := os.ReadFile(path); string(data) != kindKubeconfig {
			t.Errorf("cancel must leave the kubeconfig byte-identical:\n%s", data)
		}
		if stdout.String() != "" {
			t.Errorf("cancel must not print, got %q", stdout.String())
		}
	})

	t.Run("fzf exec failure prints the current namespace", func(t *testing.T) {
		path := kubeTestConfig(t, kindKubeconfig)
		var stdout, stderr strings.Builder
		p := &pickRecorder{err: errors.New("fzf vanished")}
		code := runNamespaceWith(nil, &stdout, &stderr, p.pick, fetchOK("default"))
		if code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if stdout.String() != "payments\n" {
			t.Errorf("stdout = %q, want the current-namespace print", stdout.String())
		}
		if data, _ := os.ReadFile(path); string(data) != kindKubeconfig {
			t.Errorf("fzf failure must not modify the kubeconfig:\n%s", data)
		}
	})

	t.Run("kubectl failure warns and prints the current namespace", func(t *testing.T) {
		path := kubeTestConfig(t, kindKubeconfig)
		var stdout, stderr strings.Builder
		p := &pickRecorder{sel: "staging", ok: true}
		fetch := func(io.Writer) ([]string, error) { return nil, errors.New("cluster unreachable") }
		code := runNamespaceWith(nil, &stdout, &stderr, p.pick, fetch)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (bare ns keeps its always-exit-0 contract)", code)
		}
		if p.called {
			t.Error("picker must not run when the namespace fetch fails")
		}
		if !strings.Contains(stderr.String(), "warning") || !strings.Contains(stderr.String(), "cluster unreachable") {
			t.Errorf("stderr should carry a warning with the cause:\n%s", stderr.String())
		}
		if stdout.String() != "payments\n" {
			t.Errorf("stdout = %q, want the current-namespace print", stdout.String())
		}
		if data, _ := os.ReadFile(path); string(data) != kindKubeconfig {
			t.Errorf("kubectl failure must not modify the kubeconfig:\n%s", data)
		}
	})

	t.Run("kubectl missing names kubectl in the warning", func(t *testing.T) {
		kubeTestConfig(t, kindKubeconfig)
		var stdout, stderr strings.Builder
		p := &pickRecorder{}
		fetch := func(io.Writer) ([]string, error) { return nil, fmt.Errorf("exec: %w", exec.ErrNotFound) }
		if code := runNamespaceWith(nil, &stdout, &stderr, p.pick, fetch); code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if !strings.Contains(stderr.String(), "kubectl") {
			t.Errorf("stderr must name kubectl as the missing tool:\n%s", stderr.String())
		}
		if stdout.String() != "payments\n" {
			t.Errorf("stdout = %q, want the current-namespace print", stdout.String())
		}
	})

	t.Run("non-interactive value never invokes the fetch", func(t *testing.T) {
		kubeTestConfig(t, kindKubeconfig)
		var stdout, stderr strings.Builder
		fetch := func(io.Writer) ([]string, error) {
			t.Error("kubectl fetch must not run non-interactively")
			return nil, nil
		}
		if code := runNamespaceWith(nil, &stdout, &stderr, nil, fetch); code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if stdout.String() != "payments\n" {
			t.Errorf("stdout = %q, want today's offline print", stdout.String())
		}
	})

	t.Run("header shows default when the context sets no namespace", func(t *testing.T) {
		cfg := strings.Replace(kindKubeconfig, "      namespace: payments\n", "", 1)
		kubeTestConfig(t, cfg)
		var stdout, stderr strings.Builder
		p := &pickRecorder{ok: false} // cancel; only the header matters here
		if code := runNamespaceWith(nil, &stdout, &stderr, p.pick, fetchOK("default", "staging")); code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if !strings.Contains(p.header, "default") {
			t.Errorf("header %q should fall back to default", p.header)
		}
	})
}

// The bare top-level provider form is read-only: it prints the account the
// list table marks CURRENT and never writes a pin — unlike `cloud <provider>`.
func TestRunProviderBarePrint(t *testing.T) {
	t.Run("aws prints the profile from env", func(t *testing.T) {
		awsListEnv(t)
		t.Setenv("AWS_PROFILE", "prod")
		cloudTestConfig(t)
		var stdout, stderr strings.Builder
		if code := runProvider("aws", nil, &stdout, &stderr, nil); code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stderr.String())
		}
		if stdout.String() != "prod\n" {
			t.Errorf("stdout = %q, want %q", stdout.String(), "prod\n")
		}
	})

	t.Run("aws falls back to default", func(t *testing.T) {
		awsListEnv(t)
		cloudTestConfig(t)
		var stdout, stderr strings.Builder
		if code := runProvider("aws", nil, &stdout, &stderr, nil); code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if stdout.String() != "default\n" {
			t.Errorf("stdout = %q, want %q", stdout.String(), "default\n")
		}
	})

	t.Run("gcp prints the active configuration", func(t *testing.T) {
		gcloudUseEnv(t)
		cloudTestConfig(t)
		var stdout, stderr strings.Builder
		if code := runProvider("gcp", nil, &stdout, &stderr, nil); code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if stdout.String() != "default\n" {
			t.Errorf("stdout = %q, want %q", stdout.String(), "default\n")
		}
	})

	t.Run("azure prints the default subscription", func(t *testing.T) {
		azureUseEnv(t, "azureProfile_default.json")
		cloudTestConfig(t)
		var stdout, stderr strings.Builder
		if code := runProvider("azure", nil, &stdout, &stderr, nil); code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if stdout.String() != "prod-subscription\n" {
			t.Errorf("stdout = %q, want %q", stdout.String(), "prod-subscription\n")
		}
	})

	t.Run("bare form never pins", func(t *testing.T) {
		gcloudUseEnv(t)
		cfgPath := cloudTestConfig(t)
		var stdout, stderr strings.Builder
		if code := runProvider("gcp", nil, &stdout, &stderr, nil); code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if _, err := os.ReadFile(cfgPath); err == nil {
			t.Error("bare provider print must not create/modify the omnictx config")
		}
	})

	t.Run("zero accounts stay quiet and never invoke the picker", func(t *testing.T) {
		t.Setenv("CLOUDSDK_CONFIG", t.TempDir()) // no configurations dir
		cloudTestConfig(t)
		var stdout, stderr strings.Builder
		p := &pickRecorder{sel: "work", ok: true}
		if code := runProvider("gcp", nil, &stdout, &stderr, p.pick); code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if p.called {
			t.Error("picker must not run with zero accounts")
		}
		if stdout.String() != "" {
			t.Errorf("stdout = %q, want empty", stdout.String())
		}
	})
}

// The interactive bare provider form: a selection performs the exact
// `<provider> <account>` switch (including the post-switch pin); cancel and
// fzf failure never write.
func TestRunProviderInteractivePick(t *testing.T) {
	t.Run("selection switches and pins", func(t *testing.T) {
		dir := gcloudUseEnv(t)
		cfgPath := cloudTestConfig(t)
		p := &pickRecorder{sel: "work", ok: true}
		var stdout, stderr strings.Builder
		if code := runProvider("gcp", nil, &stdout, &stderr, p.pick); code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stderr.String())
		}
		if data, _ := os.ReadFile(filepath.Join(dir, "active_config")); string(data) != "work" {
			t.Errorf("active_config = %q, want work", data)
		}
		if cfg, _ := os.ReadFile(cfgPath); !strings.Contains(string(cfg), "cloud: gcp") {
			t.Errorf("selection must pin the provider like the typed switch:\n%s", cfg)
		}
		if stdout.String() != "" {
			t.Errorf("switch success must be silent, got %q", stdout.String())
		}
		if got := strings.Join(p.items, ","); got != "default,work" {
			t.Errorf("picker items = %q, want the list table names", got)
		}
		if !strings.Contains(p.header, "default") {
			t.Errorf("header %q should name the current account", p.header)
		}
	})

	t.Run("current account leads the item list", func(t *testing.T) {
		// With `work` active, fzf's default highlight (the first stdin line)
		// must be `work`: Enter with no query keeps the active account.
		dir := gcloudUseEnv(t)
		cloudTestConfig(t)
		if err := os.WriteFile(filepath.Join(dir, "active_config"), []byte("work"), 0o644); err != nil {
			t.Fatal(err)
		}
		p := &pickRecorder{ok: false}
		var stdout, stderr strings.Builder
		if code := runProvider("gcp", nil, &stdout, &stderr, p.pick); code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if got := strings.Join(p.items, ","); got != "work,default" {
			t.Errorf("picker items = %q, want the current account first", got)
		}
	})

	t.Run("cancel writes nothing", func(t *testing.T) {
		dir := gcloudUseEnv(t)
		cfgPath := cloudTestConfig(t)
		p := &pickRecorder{ok: false}
		var stdout, stderr strings.Builder
		if code := runProvider("gcp", nil, &stdout, &stderr, p.pick); code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if data, _ := os.ReadFile(filepath.Join(dir, "active_config")); string(data) != "default" {
			t.Errorf("active_config = %q, want default (untouched)", data)
		}
		if _, err := os.ReadFile(cfgPath); err == nil {
			t.Error("cancel must not create/modify the omnictx config")
		}
		if stdout.String() != "" {
			t.Errorf("cancel must not print, got %q", stdout.String())
		}
	})

	t.Run("fzf exec failure falls back to the print", func(t *testing.T) {
		dir := gcloudUseEnv(t)
		cfgPath := cloudTestConfig(t)
		p := &pickRecorder{err: errors.New("fzf vanished")}
		var stdout, stderr strings.Builder
		if code := runProvider("gcp", nil, &stdout, &stderr, p.pick); code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if stdout.String() != "default\n" {
			t.Errorf("stdout = %q, want the active-account print", stdout.String())
		}
		if data, _ := os.ReadFile(filepath.Join(dir, "active_config")); string(data) != "default" {
			t.Errorf("active_config = %q, want default (untouched)", data)
		}
		if _, err := os.ReadFile(cfgPath); err == nil {
			t.Error("fallback must not create/modify the omnictx config")
		}
	})
}

// The top-level argument forms are aliases of the `cloud <provider> ...`
// spellings: identical output, identical writes, identical exit codes.
func TestRunProviderArgFormsMatchCloud(t *testing.T) {
	t.Run("list equals cloud list", func(t *testing.T) {
		awsListEnv(t)
		cloudTestConfig(t)
		var top, old, stderr strings.Builder
		if code := runProvider("aws", []string{"list"}, &top, &stderr, nil); code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if code := runCloud([]string{"aws", "list"}, &old, &stderr); code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if top.String() != old.String() || top.String() == "" {
			t.Errorf("omnictx aws list = %q, cloud aws list = %q — must be identical and non-empty", top.String(), old.String())
		}
	})

	t.Run("switch equals cloud switch", func(t *testing.T) {
		dir := gcloudUseEnv(t)
		cfgPath := cloudTestConfig(t)
		var stdout, stderr strings.Builder
		if code := runProvider("gcp", []string{"work"}, &stdout, &stderr, nil); code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stderr.String())
		}
		if data, _ := os.ReadFile(filepath.Join(dir, "active_config")); string(data) != "work" {
			t.Errorf("active_config = %q, want work", data)
		}
		if cfg, _ := os.ReadFile(cfgPath); !strings.Contains(string(cfg), "cloud: gcp") {
			t.Errorf("top-level switch must pin like the cloud spelling:\n%s", cfg)
		}
	})

	t.Run("aws region persists and prints like the cloud spelling", func(t *testing.T) {
		awsListEnv(t)
		cfgPath := cloudTestConfig(t)
		var stdout, stderr strings.Builder
		if code := runProvider("aws", []string{"region", "eu-central-1"}, &stdout, &stderr, nil); code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stderr.String())
		}
		if data, _ := os.ReadFile(cfgPath); !strings.Contains(string(data), "aws_region: eu-central-1") {
			t.Errorf("config missing aws_region after top-level region form:\n%s", data)
		}
		stdout.Reset()
		if code := runProvider("aws", []string{"region"}, &stdout, &stderr, nil); code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if stdout.String() != "eu-central-1\n" {
			t.Errorf("stdout = %q, want the effective region", stdout.String())
		}
	})

	t.Run("unknown account exits 2 like the cloud spelling", func(t *testing.T) {
		gcloudUseEnv(t)
		cloudTestConfig(t)
		var stdout, stderr strings.Builder
		if code := runProvider("gcp", []string{"prod"}, &stdout, &stderr, nil); code != 2 {
			t.Fatalf("exit code = %d, want 2", code)
		}
	})

	t.Run("too many arguments exit 2 with usage", func(t *testing.T) {
		gcloudUseEnv(t)
		cloudTestConfig(t)
		var stdout, stderr strings.Builder
		if code := runProvider("gcp", []string{"work", "extra"}, &stdout, &stderr, nil); code != 2 {
			t.Fatalf("exit code = %d, want 2", code)
		}
		if !strings.Contains(stderr.String(), "usage:") {
			t.Errorf("stderr should show usage:\n%s", stderr.String())
		}
	})
}

// cloudTestConfig points OMNICTX_CONFIG at a temp file and neutralizes
// OMNICTX_CLOUD so the ambient environment cannot leak into the test.
func cloudTestConfig(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	t.Setenv("OMNICTX_CONFIG", path)
	t.Setenv("OMNICTX_CLOUD", "") // empty value is ignored by config.Resolve
	return path
}

func TestRunCloudPersistValues(t *testing.T) {
	tests := []struct {
		name string
		arg  string
		want string // value expected after "cloud: "
	}{
		{"azure", "azure", "azure"},
		{"aws", "aws", "aws"},
		{"gcp", "gcp", "gcp"},
		{"auto", "auto", "auto"},
		{"none", "none", "none"},
		{"uppercase is normalized", "AWS", "aws"},
		{"surrounding spaces are trimmed", " gcp ", "gcp"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := cloudTestConfig(t)
			var stdout, stderr strings.Builder

			if code := runCloud([]string{tt.arg}, &stdout, &stderr); code != 0 {
				t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stderr.String())
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("config not written: %v", err)
			}
			if want := "cloud: " + tt.want; !strings.Contains(string(data), want) {
				t.Errorf("config missing %q:\n%s", want, data)
			}
		})
	}
}

// Only the cloud: line may change; comments and other keys must survive.
func TestRunCloudPreservesOtherLines(t *testing.T) {
	path := cloudTestConfig(t)
	orig := "# my precious comment\nenabled: true\ncloud: auto\nseparator: \" \"\n"
	if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr strings.Builder
	if code := runCloud([]string{"aws"}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stderr.String())
	}

	data, _ := os.ReadFile(path)
	got := string(data)
	for _, want := range []string{"# my precious comment", "enabled: true", "cloud: aws", `separator: " "`} {
		if !strings.Contains(got, want) {
			t.Errorf("config missing %q after update:\n%s", want, got)
		}
	}
	if strings.Contains(got, "cloud: auto") {
		t.Errorf("old cloud value survived:\n%s", got)
	}
}

func TestRunCloudCreatesFileAndDir(t *testing.T) {
	// Parent directory does not exist yet — the write must create it.
	path := filepath.Join(t.TempDir(), "nested", "dir", "config.yaml")
	t.Setenv("OMNICTX_CONFIG", path)
	t.Setenv("OMNICTX_CLOUD", "")

	var stdout, stderr strings.Builder
	if code := runCloud([]string{"gcp"}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stderr.String())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("config not created: %v", err)
	}
	if !strings.Contains(string(data), "cloud: gcp") {
		t.Errorf("config missing cloud: gcp:\n%s", data)
	}
}

func TestRunCloudRejectsInvalid(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{"typo", []string{"awz"}},
		{"empty", []string{""}},
		{"too many args", []string{"azure", "sub", "extra"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := cloudTestConfig(t)
			orig := "cloud: azure\n"
			if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
				t.Fatal(err)
			}

			var stdout, stderr strings.Builder
			if code := runCloud(tt.args, &stdout, &stderr); code != 2 {
				t.Fatalf("exit code = %d, want 2", code)
			}
			if !strings.Contains(stderr.String(), "azure|aws|gcp|auto|none") {
				t.Errorf("stderr should name the allowed values:\n%s", stderr.String())
			}
			if data, _ := os.ReadFile(path); string(data) != orig {
				t.Errorf("config must not be modified on a usage error:\n%s", data)
			}
		})
	}
}

func TestRunCloudReadBack(t *testing.T) {
	tests := []struct {
		name       string
		fileCloud  string // "" = no config file
		envCloud   string // "" = unset
		wantStdout string
	}{
		{"value from config file", "gcp", "", "gcp\n"},
		{"env overrides config", "gcp", "aws", "aws\n"},
		{"nothing configured falls back to auto", "", "", "auto\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := cloudTestConfig(t)
			if tt.fileCloud != "" {
				if err := os.WriteFile(path, []byte("cloud: "+tt.fileCloud+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if tt.envCloud != "" {
				t.Setenv("OMNICTX_CLOUD", tt.envCloud)
			}

			var stdout, stderr strings.Builder
			if code := runCloud(nil, &stdout, &stderr); code != 0 {
				t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stderr.String())
			}
			if stdout.String() != tt.wantStdout {
				t.Errorf("stdout = %q, want %q", stdout.String(), tt.wantStdout)
			}
		})
	}
}

func TestRunCloudOnOffAliases(t *testing.T) {
	t.Run("off persists none, on persists auto", func(t *testing.T) {
		path := cloudTestConfig(t)
		var stdout, stderr strings.Builder

		if code := runCloud([]string{"off"}, &stdout, &stderr); code != 0 {
			t.Fatalf("cloud off: exit %d (stderr: %s)", code, stderr.String())
		}
		if data, _ := os.ReadFile(path); !strings.Contains(string(data), "cloud: none") {
			t.Errorf("after off, config should contain cloud: none:\n%s", data)
		}

		if code := runCloud([]string{"on"}, &stdout, &stderr); code != 0 {
			t.Fatalf("cloud on: exit %d (stderr: %s)", code, stderr.String())
		}
		if data, _ := os.ReadFile(path); !strings.Contains(string(data), "cloud: auto") {
			t.Errorf("after on, config should contain cloud: auto:\n%s", data)
		}
	})

	t.Run("on lifts the global mute exposing only cloud, off leaves the mute alone", func(t *testing.T) {
		path := cloudTestConfig(t)
		if err := os.WriteFile(path, []byte("enabled: false\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr strings.Builder

		if code := runCloud([]string{"off"}, &stdout, &stderr); code != 0 {
			t.Fatalf("cloud off: exit %d (stderr: %s)", code, stderr.String())
		}
		if data, _ := os.ReadFile(path); !strings.Contains(string(data), "enabled: false") {
			t.Errorf("cloud off must not touch enabled:\n%s", data)
		}

		if code := runCloud([]string{"on"}, &stdout, &stderr); code != 0 {
			t.Fatalf("cloud on: exit %d (stderr: %s)", code, stderr.String())
		}
		data, _ := os.ReadFile(path)
		for _, want := range []string{"enabled: true", "cloud: auto", "kube: false"} {
			if !strings.Contains(string(data), want) {
				t.Errorf("after cloud on from muted state, config missing %q:\n%s", want, data)
			}
		}
	})

	t.Run("on without the mute touches only cloud", func(t *testing.T) {
		path := cloudTestConfig(t)
		if err := os.WriteFile(path, []byte("cloud: none\nkube: true\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr strings.Builder

		if code := runCloud([]string{"on"}, &stdout, &stderr); code != 0 {
			t.Fatalf("cloud on: exit %d (stderr: %s)", code, stderr.String())
		}
		data, _ := os.ReadFile(path)
		if !strings.Contains(string(data), "cloud: auto") {
			t.Errorf("after cloud on, config missing cloud: auto:\n%s", data)
		}
		if !strings.Contains(string(data), "kube: true") {
			t.Errorf("cloud on without the mute must not touch kube:\n%s", data)
		}
	})

	t.Run("plain auto does not lift the global mute", func(t *testing.T) {
		path := cloudTestConfig(t)
		if err := os.WriteFile(path, []byte("enabled: false\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr strings.Builder

		if code := runCloud([]string{"auto"}, &stdout, &stderr); code != 0 {
			t.Fatalf("cloud auto: exit %d (stderr: %s)", code, stderr.String())
		}
		if data, _ := os.ReadFile(path); !strings.Contains(string(data), "enabled: false") {
			t.Errorf("cloud auto must not touch enabled:\n%s", data)
		}
	})

	t.Run("off then on loses a provider pin (documented)", func(t *testing.T) {
		path := cloudTestConfig(t)
		var stdout, stderr strings.Builder

		for _, arg := range []string{"aws", "off", "on"} {
			if code := runCloud([]string{arg}, &stdout, &stderr); code != 0 {
				t.Fatalf("cloud %s: exit %d", arg, code)
			}
		}
		data, _ := os.ReadFile(path)
		if !strings.Contains(string(data), "cloud: auto") || strings.Contains(string(data), "cloud: aws") {
			t.Errorf("after aws->off->on, want cloud: auto (pin not remembered):\n%s", data)
		}
	})
}

func TestRunKubeOnOffToggle(t *testing.T) {
	kubeconfigPath := kubeTestConfig(t, kindKubeconfig)
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	t.Setenv("OMNICTX_CONFIG", cfgPath)
	orig := "# keep me\nenabled: true\n"
	if err := os.WriteFile(cfgPath, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr strings.Builder
	if code := runKube([]string{"off"}, &stdout, &stderr); code != 0 {
		t.Fatalf("kube off: exit %d (stderr: %s)", code, stderr.String())
	}
	data, _ := os.ReadFile(cfgPath)
	for _, want := range []string{"kube: false", "# keep me", "enabled: true"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("config missing %q after kube off:\n%s", want, data)
		}
	}
	// The toggle must never touch the kubeconfig.
	if kc, _ := os.ReadFile(kubeconfigPath); string(kc) != kindKubeconfig {
		t.Errorf("kubeconfig modified by kube off:\n%s", kc)
	}

	if code := runKube([]string{"on"}, &stdout, &stderr); code != 0 {
		t.Fatalf("kube on: exit %d (stderr: %s)", code, stderr.String())
	}
	if data, _ := os.ReadFile(cfgPath); !strings.Contains(string(data), "kube: true") {
		t.Errorf("config missing kube: true after kube on:\n%s", data)
	}
}

// `omnictx on` means "show everything": it lifts the mute AND turns hidden
// parts back on (kube: false -> true, cloud: none -> auto), while a concrete
// provider pin stays untouched. `omnictx off` only sets the mute.
func TestRunEnableOnRestoresBothParts(t *testing.T) {
	t.Run("hidden parts are turned back on", func(t *testing.T) {
		path := cloudTestConfig(t)
		if err := os.WriteFile(path, []byte("enabled: false\nkube: false\ncloud: none\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if code := runEnable(true); code != 0 {
			t.Fatalf("omnictx on: exit %d", code)
		}
		data, _ := os.ReadFile(path)
		for _, want := range []string{"enabled: true", "kube: true", "cloud: auto"} {
			if !strings.Contains(string(data), want) {
				t.Errorf("after omnictx on, config missing %q:\n%s", want, data)
			}
		}
	})

	t.Run("a provider pin survives on", func(t *testing.T) {
		path := cloudTestConfig(t)
		if err := os.WriteFile(path, []byte("enabled: false\ncloud: azure\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if code := runEnable(true); code != 0 {
			t.Fatalf("omnictx on: exit %d", code)
		}
		data, _ := os.ReadFile(path)
		for _, want := range []string{"enabled: true", "cloud: azure"} {
			if !strings.Contains(string(data), want) {
				t.Errorf("after omnictx on, config missing %q:\n%s", want, data)
			}
		}
	})

	t.Run("off only sets the mute", func(t *testing.T) {
		path := cloudTestConfig(t)
		if err := os.WriteFile(path, []byte("kube: false\ncloud: none\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if code := runEnable(false); code != 0 {
			t.Fatalf("omnictx off: exit %d", code)
		}
		data, _ := os.ReadFile(path)
		for _, want := range []string{"enabled: false", "kube: false", "cloud: none"} {
			if !strings.Contains(string(data), want) {
				t.Errorf("after omnictx off, config missing %q:\n%s", want, data)
			}
		}
	})
}

// `kube on` while globally muted (omnictx off) must lift the mute exposing
// ONLY the kube segment — the cloud slot goes to none; `kube off` must leave
// the mute untouched, and `kube on` without the mute must not touch cloud.
func TestRunKubeOnLiftsGlobalMute(t *testing.T) {
	kubeTestConfig(t, kindKubeconfig)
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	t.Setenv("OMNICTX_CONFIG", cfgPath)
	if err := os.WriteFile(cfgPath, []byte("enabled: false\ncloud: auto\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr strings.Builder
	if code := runKube([]string{"off"}, &stdout, &stderr); code != 0 {
		t.Fatalf("kube off: exit %d (stderr: %s)", code, stderr.String())
	}
	if data, _ := os.ReadFile(cfgPath); !strings.Contains(string(data), "enabled: false") {
		t.Errorf("kube off must not touch enabled:\n%s", data)
	}

	if code := runKube([]string{"on"}, &stdout, &stderr); code != 0 {
		t.Fatalf("kube on: exit %d (stderr: %s)", code, stderr.String())
	}
	data, _ := os.ReadFile(cfgPath)
	for _, want := range []string{"enabled: true", "kube: true", "cloud: none"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("after kube on from muted state, config missing %q:\n%s", want, data)
		}
	}

	// Not muted anymore: kube on must touch only kube, cloud stays as-is.
	if code := runCloud([]string{"on"}, &stdout, &stderr); code != 0 {
		t.Fatalf("cloud on: exit %d (stderr: %s)", code, stderr.String())
	}
	if code := runKube([]string{"on"}, &stdout, &stderr); code != 0 {
		t.Fatalf("kube on: exit %d (stderr: %s)", code, stderr.String())
	}
	data, _ = os.ReadFile(cfgPath)
	for _, want := range []string{"enabled: true", "kube: true", "cloud: auto"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("after cloud on + kube on, config missing %q:\n%s", want, data)
		}
	}
}

// Even a context literally named "off" is not switchable: the toggle wins and
// the kubeconfig stays byte-identical.
func TestRunKubeOffReservedOverContextName(t *testing.T) {
	cfg := `apiVersion: v1
kind: Config
current-context: kind-1
contexts:
  - name: kind-1
    context:
      cluster: kind-1
  - name: "off"
    context:
      cluster: sneaky
`
	kubeconfigPath := kubeTestConfig(t, cfg)
	t.Setenv("OMNICTX_CONFIG", filepath.Join(t.TempDir(), "config.yaml"))

	var stdout, stderr strings.Builder
	if code := runKube([]string{"off"}, &stdout, &stderr); code != 0 {
		t.Fatalf("kube off: exit %d", code)
	}
	if kc, _ := os.ReadFile(kubeconfigPath); string(kc) != cfg {
		t.Errorf("kubeconfig must stay byte-identical:\n%s", kc)
	}
}

func TestGatherSkipsKubeWhenDisabled(t *testing.T) {
	kubeTestConfig(t, kindKubeconfig)

	cfg := config.Defaults()
	cfg.Cloud = config.CloudNone

	cfg.Kube = false
	if data := gather(cfg, "/nonexistent-home", os.LookupEnv); data.Kube != "" || data.Namespace != "" {
		t.Errorf("kube disabled: gather = %+v, want empty kube/namespace", data)
	}

	cfg.Kube = true
	if data := gather(cfg, "/nonexistent-home", os.LookupEnv); data.Kube != "kind-1" || data.Namespace != "payments" {
		t.Errorf("kube enabled: gather = %+v, want kind-1/payments", data)
	}
}

// Regression: setConfigKeys must never match a nested key (colors.kube broke
// the user's YAML when `kube off` replaced "  kube: cyan" inside colors).
func TestSetConfigKeyIgnoresNestedKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	orig := "enabled: true\ncolors:\n  cloud: blue\n  kube: cyan\n  namespace: dim\n"
	if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := setConfigKeys(path, "kube", "false"); err != nil {
		t.Fatalf("setConfigKeys: %v", err)
	}

	data, _ := os.ReadFile(path)
	got := string(data)
	for _, want := range []string{"kube: false", "  kube: cyan", "  namespace: dim", "  cloud: blue"} {
		if !strings.Contains(got, want) {
			t.Errorf("config missing %q after update:\n%s", want, got)
		}
	}
	// The top-level key must sit at column 0 and the nested block stay intact.
	if !strings.HasPrefix(got, "kube: false\n") {
		t.Errorf("new key should be prepended at top level:\n%s", got)
	}
}

// removeConfigKey deletes only the named top-level line; everything else —
// comments, other keys, identically named nested keys — must survive, and
// removing an absent key (or from a missing file) is a silent no-op.
func TestRemoveConfigKey(t *testing.T) {
	t.Run("removes only the top-level line", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.yaml")
		orig := "# my precious comment\naws_region: eu-central-1\naws_profile: prod\ncolors:\n  aws_region: red\n"
		if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := removeConfigKey(path, "aws_region"); err != nil {
			t.Fatalf("removeConfigKey: %v", err)
		}
		data, _ := os.ReadFile(path)
		want := "# my precious comment\naws_profile: prod\ncolors:\n  aws_region: red\n"
		if string(data) != want {
			t.Errorf("config after removal:\n%s\nwant:\n%s", data, want)
		}
	})

	t.Run("removal is idempotent", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.yaml")
		orig := "enabled: true\n"
		if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := removeConfigKey(path, "aws_region"); err != nil {
				t.Fatalf("removeConfigKey: %v", err)
			}
		}
		if data, _ := os.ReadFile(path); string(data) != orig {
			t.Errorf("absent key must leave the file byte-identical:\n%s", data)
		}
	})

	t.Run("missing file is success and is not created", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := removeConfigKey(path, "aws_region"); err != nil {
			t.Fatalf("removeConfigKey on missing file: %v", err)
		}
		if _, err := os.Stat(path); err == nil {
			t.Error("removal must not create the config file")
		}
	})
}

// awsListEnv points the AWS config at the named fixture and neutralizes the
// profile/region env vars so the ambient environment cannot leak in.
func awsListEnv(t *testing.T) {
	t.Helper()
	// Hermetic home: keep the developer's real ~/.aws/credentials out of the run.
	t.Setenv("HOME", t.TempDir())
	abs, err := filepath.Abs(filepath.Join("..", "..", "testdata", "aws_config_named.ini"))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_CONFIG_FILE", abs)
	for _, k := range []string{"AWS_PROFILE", "AWS_VAULT", "AWS_REGION", "AWS_DEFAULT_REGION"} {
		t.Setenv(k, "")
	}
}

func TestRunCloudProviderList(t *testing.T) {
	t.Run("aws table with default current", func(t *testing.T) {
		awsListEnv(t)
		var stdout, stderr strings.Builder
		if code := runCloud([]string{"aws", "list"}, &stdout, &stderr); code != 0 {
			t.Fatalf("exit code = %d (stderr: %s)", code, stderr.String())
		}
		lines := strings.Split(strings.TrimRight(stdout.String(), "\n"), "\n")
		if len(lines) != 3 {
			t.Fatalf("want header + 2 rows, got:\n%s", stdout.String())
		}
		for _, col := range []string{"CURRENT", "NAME", "REGION"} {
			if !strings.Contains(lines[0], col) {
				t.Errorf("header missing %q: %q", col, lines[0])
			}
		}
		if !strings.HasPrefix(lines[1], "*") || !strings.Contains(lines[1], "default") || !strings.Contains(lines[1], "us-east-1") {
			t.Errorf("default row = %q, want marked with region", lines[1])
		}
		if strings.HasPrefix(lines[2], "*") || !strings.Contains(lines[2], "prod") || !strings.Contains(lines[2], "eu-west-1") {
			t.Errorf("prod row = %q, want unmarked with region", lines[2])
		}
	})

	t.Run("aws current follows AWS_PROFILE", func(t *testing.T) {
		awsListEnv(t)
		t.Setenv("AWS_PROFILE", "prod")
		var stdout, stderr strings.Builder
		if code := runCloud([]string{"aws", "list"}, &stdout, &stderr); code != 0 {
			t.Fatalf("exit code = %d", code)
		}
		lines := strings.Split(strings.TrimRight(stdout.String(), "\n"), "\n")
		if strings.HasPrefix(lines[1], "*") || !strings.HasPrefix(lines[2], "*") {
			t.Errorf("marker should follow AWS_PROFILE=prod:\n%s", stdout.String())
		}
	})

	t.Run("gcp table with active from active_config", func(t *testing.T) {
		t.Setenv("CLOUDSDK_CONFIG", filepath.Join("..", "..", "testdata", "gcloud"))
		t.Setenv("CLOUDSDK_ACTIVE_CONFIG_NAME", "")
		var stdout, stderr strings.Builder
		if code := runCloud([]string{"gcp", "list"}, &stdout, &stderr); code != 0 {
			t.Fatalf("exit code = %d", code)
		}
		out := stdout.String()
		for _, want := range []string{"CURRENT", "ACCOUNT", "PROJECT", "me@example.com", "my-work-project"} {
			if !strings.Contains(out, want) {
				t.Errorf("gcp list missing %q:\n%s", want, out)
			}
		}
		for l := range strings.SplitSeq(out, "\n") {
			if strings.HasPrefix(l, "*") && !strings.Contains(l, "work") {
				t.Errorf("active row should be work: %q", l)
			}
		}
	})

	t.Run("azure table with isDefault current", func(t *testing.T) {
		dir := t.TempDir()
		src, _ := os.ReadFile(filepath.Join("..", "..", "testdata", "azureProfile_default.json"))
		if err := os.WriteFile(filepath.Join(dir, "azureProfile.json"), src, 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AZURE_CONFIG_DIR", dir)
		var stdout, stderr strings.Builder
		if code := runCloud([]string{"azure", "list"}, &stdout, &stderr); code != 0 {
			t.Fatalf("exit code = %d", code)
		}
		lines := strings.Split(strings.TrimRight(stdout.String(), "\n"), "\n")
		if len(lines) != 3 {
			t.Fatalf("want header + 2 rows, got:\n%s", stdout.String())
		}
		if !strings.Contains(lines[0], "ID") || !strings.Contains(lines[0], "STATE") {
			t.Errorf("header = %q, want ID and STATE columns", lines[0])
		}
		if strings.HasPrefix(lines[1], "*") || !strings.HasPrefix(lines[2], "*") || !strings.Contains(lines[2], "prod-subscription") {
			t.Errorf("isDefault marker misplaced:\n%s", stdout.String())
		}
	})

	t.Run("empty source stays quiet", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "missing"))
		var stdout, stderr strings.Builder
		if code := runCloud([]string{"aws", "list"}, &stdout, &stderr); code != 0 || stdout.String() != "" {
			t.Errorf("want quiet exit 0, got code=%d out=%q", code, stdout.String())
		}
	})

	t.Run("invalid two-arg forms are usage errors", func(t *testing.T) {
		// Hermetic AWS sources: `aws gcp` is an unknown-profile switch (exit 2)
		// only when profiles are readable; with no ~/.aws at all (e.g. CI) it
		// is a broken source (exit 1).
		awsListEnv(t)
		for _, args := range [][]string{{"aws", "gcp"}, {"none", "list"}, {"banana", "list"}} {
			var stdout, stderr strings.Builder
			if code := runCloud(args, &stdout, &stderr); code != 2 {
				t.Errorf("%v: exit code = %d, want 2", args, code)
			}
		}
	})
}

func TestRunCloudBareList(t *testing.T) {
	t.Run("follows the effective selection", func(t *testing.T) {
		awsListEnv(t)
		path := cloudTestConfig(t) // isolated OMNICTX_CONFIG + empty OMNICTX_CLOUD
		if err := os.WriteFile(path, []byte("cloud: aws\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr strings.Builder
		if code := runCloud([]string{"list"}, &stdout, &stderr); code != 0 {
			t.Fatalf("exit code = %d", code)
		}
		if !strings.Contains(stdout.String(), "REGION") || !strings.Contains(stdout.String(), "prod") {
			t.Errorf("bare list should print the aws table:\n%s", stdout.String())
		}
	})

	t.Run("selection none stays quiet", func(t *testing.T) {
		awsListEnv(t)
		path := cloudTestConfig(t)
		if err := os.WriteFile(path, []byte("cloud: none\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr strings.Builder
		if code := runCloud([]string{"list"}, &stdout, &stderr); code != 0 || stdout.String() != "" {
			t.Errorf("want quiet exit 0, got code=%d out=%q", code, stdout.String())
		}
	})

	t.Run("list is never persisted as a value", func(t *testing.T) {
		awsListEnv(t)
		path := cloudTestConfig(t)
		var stdout, stderr strings.Builder
		if code := runCloud([]string{"list"}, &stdout, &stderr); code != 0 {
			t.Fatalf("exit code = %d", code)
		}
		if _, err := os.ReadFile(path); err == nil {
			t.Error("bare list must not create/modify the config file")
		}
	})
}

// gcloudUseEnv copies the gcloud fixtures into a writable temp dir.
func gcloudUseEnv(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "configurations"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"config_default", "config_work"} {
		src, err := os.ReadFile(filepath.Join("..", "..", "testdata", "gcloud", "configurations", n))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "configurations", n), src, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "active_config"), []byte("default"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLOUDSDK_CONFIG", dir)
	t.Setenv("CLOUDSDK_ACTIVE_CONFIG_NAME", "")
	return dir
}

// azureUseEnv copies an azureProfile fixture into a writable temp dir.
func azureUseEnv(t *testing.T, fixture string) string {
	t.Helper()
	dir := t.TempDir()
	src, err := os.ReadFile(filepath.Join("..", "..", "testdata", fixture))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "azureProfile.json"), src, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AZURE_CONFIG_DIR", dir)
	return dir
}

func TestRunCloudSwitchGcp(t *testing.T) {
	t.Run("by name", func(t *testing.T) {
		dir := gcloudUseEnv(t)
		cfgPath := cloudTestConfig(t)
		var stdout, stderr strings.Builder
		if code := runCloud([]string{"gcp", "work"}, &stdout, &stderr); code != 0 {
			t.Fatalf("exit code = %d (stderr: %s)", code, stderr.String())
		}
		data, _ := os.ReadFile(filepath.Join(dir, "active_config"))
		if string(data) != "work" {
			t.Errorf("active_config = %q, want work", data)
		}
		// A successful switch also pins the provider as the displayed cloud.
		cfg, _ := os.ReadFile(cfgPath)
		if !strings.Contains(string(cfg), "cloud: gcp") {
			t.Errorf("omnictx config should gain cloud: gcp after switch:\n%s", cfg)
		}
	})

	t.Run("switch while muted flips state but never the display toggles", func(t *testing.T) {
		gcloudUseEnv(t)
		cfgPath := cloudTestConfig(t)
		if err := os.WriteFile(cfgPath, []byte("enabled: false\nkube: true\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr strings.Builder
		if code := runCloud([]string{"gcp", "work"}, &stdout, &stderr); code != 0 {
			t.Fatalf("exit code = %d (stderr: %s)", code, stderr.String())
		}
		data, _ := os.ReadFile(cfgPath)
		for _, want := range []string{"enabled: false", "kube: true", "cloud: gcp"} {
			if !strings.Contains(string(data), want) {
				t.Errorf("after switch under the mute, config missing %q:\n%s", want, data)
			}
		}
	})

	t.Run("via alias from omnictx config", func(t *testing.T) {
		dir := gcloudUseEnv(t)
		path := cloudTestConfig(t)
		if err := os.WriteFile(path, []byte("aliases:\n  gcp:\n    w: work\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr strings.Builder
		if code := runCloud([]string{"gcp", "w"}, &stdout, &stderr); code != 0 {
			t.Fatalf("exit code = %d (stderr: %s)", code, stderr.String())
		}
		data, _ := os.ReadFile(filepath.Join(dir, "active_config"))
		if string(data) != "work" {
			t.Errorf("active_config = %q, want work (via alias)", data)
		}
	})

	t.Run("unknown configuration lists available and exits 2", func(t *testing.T) {
		gcloudUseEnv(t)
		cloudTestConfig(t)
		var stdout, stderr strings.Builder
		if code := runCloud([]string{"gcp", "prod"}, &stdout, &stderr); code != 2 {
			t.Fatalf("exit code = %d, want 2", code)
		}
		for _, want := range []string{"default", "work"} {
			if !strings.Contains(stderr.String(), want) {
				t.Errorf("stderr missing %q:\n%s", want, stderr.String())
			}
		}
	})

	// `use` is no longer reserved: a configuration literally named `use` is
	// switchable via the two-argument form.
	t.Run("configuration named use still works", func(t *testing.T) {
		dir := gcloudUseEnv(t)
		if err := os.WriteFile(filepath.Join(dir, "configurations", "config_use"), []byte(""), 0o644); err != nil {
			t.Fatal(err)
		}
		cloudTestConfig(t)
		var stdout, stderr strings.Builder
		if code := runCloud([]string{"gcp", "use"}, &stdout, &stderr); code != 0 {
			t.Fatalf("exit code = %d (stderr: %s)", code, stderr.String())
		}
		data, _ := os.ReadFile(filepath.Join(dir, "active_config"))
		if string(data) != "use" {
			t.Errorf("active_config = %q, want use", data)
		}
	})
}

func TestRunCloudSwitchAzure(t *testing.T) {
	t.Run("by id via alias", func(t *testing.T) {
		dir := azureUseEnv(t, "azureProfile_dupnames.json")
		path := cloudTestConfig(t)
		if err := os.WriteFile(path, []byte("aliases:\n  azure:\n    second: bbbb-2222\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr strings.Builder
		if code := runCloud([]string{"azure", "second"}, &stdout, &stderr); code != 0 {
			t.Fatalf("exit code = %d (stderr: %s)", code, stderr.String())
		}
		data, _ := os.ReadFile(filepath.Join(dir, "azureProfile.json"))
		if !strings.Contains(string(data), `"keep-me-i-am-an-unknown-field"`) {
			t.Errorf("unknown field lost:\n%s", data)
		}
		// A successful switch also pins the provider as the displayed cloud.
		cfg, _ := os.ReadFile(path)
		if !strings.Contains(string(cfg), "cloud: azure") {
			t.Errorf("omnictx config should gain cloud: azure after switch:\n%s", cfg)
		}
	})

	t.Run("failed switch does not pin the cloud", func(t *testing.T) {
		azureUseEnv(t, "azureProfile_default.json")
		cfgPath := cloudTestConfig(t)
		var stdout, stderr strings.Builder
		if code := runCloud([]string{"azure", "nope"}, &stdout, &stderr); code != 2 {
			t.Fatalf("exit code = %d, want 2", code)
		}
		if _, err := os.ReadFile(cfgPath); err == nil {
			t.Error("failed switch must not create/modify the omnictx config")
		}
	})

	t.Run("duplicate name asks for the id", func(t *testing.T) {
		azureUseEnv(t, "azureProfile_dupnames.json")
		cloudTestConfig(t)
		var stdout, stderr strings.Builder
		if code := runCloud([]string{"azure", "N/A(tenant level account)"}, &stdout, &stderr); code != 2 {
			t.Fatalf("exit code = %d, want 2", code)
		}
		if !strings.Contains(stderr.String(), "aaaa-1111") || !strings.Contains(stderr.String(), "bbbb-2222") {
			t.Errorf("stderr should list both candidate ids:\n%s", stderr.String())
		}
	})

	t.Run("missing profile is an I/O error", func(t *testing.T) {
		t.Setenv("AZURE_CONFIG_DIR", t.TempDir())
		cloudTestConfig(t)
		var stdout, stderr strings.Builder
		if code := runCloud([]string{"azure", "x"}, &stdout, &stderr); code != 1 {
			t.Fatalf("exit code = %d, want 1", code)
		}
	})

	// `use` is no longer reserved: a subscription literally named `use` is
	// switchable via the two-argument form.
	t.Run("subscription named use still works", func(t *testing.T) {
		dir := azureUseEnv(t, "azureProfile_named_use.json")
		cloudTestConfig(t)
		var stdout, stderr strings.Builder
		if code := runCloud([]string{"azure", "use"}, &stdout, &stderr); code != 0 {
			t.Fatalf("exit code = %d (stderr: %s)", code, stderr.String())
		}
		data, _ := os.ReadFile(filepath.Join(dir, "azureProfile.json"))
		if !strings.Contains(string(data), `"use"`) {
			t.Errorf("subscription named use missing from result:\n%s", data)
		}
	})
}

func TestRunCloudSwitchAws(t *testing.T) {
	t.Run("switch persists aws_profile and pins the cloud", func(t *testing.T) {
		awsListEnv(t)
		cfgPath := cloudTestConfig(t)
		orig := "# my precious comment\nenabled: true\n"
		if err := os.WriteFile(cfgPath, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		fixture, _ := os.ReadFile(os.Getenv("AWS_CONFIG_FILE"))

		var stdout, stderr strings.Builder
		if code := runCloud([]string{"aws", "prod"}, &stdout, &stderr); code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stderr.String())
		}
		data, _ := os.ReadFile(cfgPath)
		for _, want := range []string{"aws_profile: prod", "cloud: aws", "# my precious comment", "enabled: true"} {
			if !strings.Contains(string(data), want) {
				t.Errorf("config missing %q after switch:\n%s", want, data)
			}
		}
		// A successful switch is silent, like the gcp/azure switches.
		if stderr.Len() != 0 {
			t.Errorf("stderr must be empty on success:\n%s", stderr.String())
		}
		// ~/.aws stays read-only: the source file is byte-identical and no
		// ~/.aws directory appeared in the hermetic home.
		if after, _ := os.ReadFile(os.Getenv("AWS_CONFIG_FILE")); string(after) != string(fixture) {
			t.Errorf("~/.aws/config must not be modified:\n%s", after)
		}
		if _, err := os.Stat(filepath.Join(os.Getenv("HOME"), ".aws")); err == nil {
			t.Error("switch must not create anything under ~/.aws")
		}
	})

	t.Run("credentials-only profile is accepted", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		if err := os.MkdirAll(filepath.Join(home, ".aws"), 0o755); err != nil {
			t.Fatal(err)
		}
		src, _ := os.ReadFile(filepath.Join("..", "..", "testdata", "aws_credentials_extra.ini"))
		if err := os.WriteFile(filepath.Join(home, ".aws", "credentials"), src, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AWS_CONFIG_FILE", filepath.Join(home, "missing"))
		cfgPath := cloudTestConfig(t)

		var stdout, stderr strings.Builder
		if code := runCloud([]string{"aws", "ci-only"}, &stdout, &stderr); code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stderr.String())
		}
		if data, _ := os.ReadFile(cfgPath); !strings.Contains(string(data), "aws_profile: ci-only") {
			t.Errorf("config missing aws_profile: ci-only:\n%s", data)
		}
	})

	t.Run("alias resolves before validation", func(t *testing.T) {
		awsListEnv(t)
		cfgPath := cloudTestConfig(t)
		if err := os.WriteFile(cfgPath, []byte("aliases:\n  aws:\n    p: prod\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr strings.Builder
		if code := runCloud([]string{"aws", "p"}, &stdout, &stderr); code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stderr.String())
		}
		if data, _ := os.ReadFile(cfgPath); !strings.Contains(string(data), "aws_profile: prod") {
			t.Errorf("config should contain the canonical name:\n%s", data)
		}
	})

	t.Run("unknown profile exits 2 and writes nothing", func(t *testing.T) {
		awsListEnv(t)
		cfgPath := cloudTestConfig(t)
		var stdout, stderr strings.Builder
		if code := runCloud([]string{"aws", "nope"}, &stdout, &stderr); code != 2 {
			t.Fatalf("exit code = %d, want 2 (stderr: %s)", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), `"nope"`) {
			t.Errorf("stderr should name the unknown profile:\n%s", stderr.String())
		}
		if _, err := os.ReadFile(cfgPath); err == nil {
			t.Error("failed switch must not create/modify the omnictx config")
		}
	})

	t.Run("unreadable sources exit 1 and write nothing", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir()) // no ~/.aws at all
		t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "missing"))
		cfgPath := cloudTestConfig(t)
		var stdout, stderr strings.Builder
		if code := runCloud([]string{"aws", "anything"}, &stdout, &stderr); code != 1 {
			t.Fatalf("exit code = %d, want 1 (stderr: %s)", code, stderr.String())
		}
		if _, err := os.ReadFile(cfgPath); err == nil {
			t.Error("failed switch must not create/modify the omnictx config")
		}
	})

	// A switch changes state, not visibility: under a persisted mute the
	// profile and pin are still written, but enabled/kube stay untouched —
	// the prompt shows the result only after `on` / `cloud on`.
	t.Run("switch while muted flips state but never the display toggles", func(t *testing.T) {
		awsListEnv(t)
		cfgPath := cloudTestConfig(t)
		if err := os.WriteFile(cfgPath, []byte("enabled: false\nkube: true\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr strings.Builder
		if code := runCloud([]string{"aws", "prod"}, &stdout, &stderr); code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stderr.String())
		}
		data, _ := os.ReadFile(cfgPath)
		for _, want := range []string{"enabled: false", "kube: true", "cloud: aws", "aws_profile: prod"} {
			if !strings.Contains(string(data), want) {
				t.Errorf("after switch under the mute, config missing %q:\n%s", want, data)
			}
		}
	})

	t.Run("list stays reserved and never writes aws_profile", func(t *testing.T) {
		awsListEnv(t)
		cfgPath := cloudTestConfig(t)
		var stdout, stderr strings.Builder
		if code := runCloud([]string{"aws", "list"}, &stdout, &stderr); code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if !strings.Contains(stdout.String(), "NAME") {
			t.Errorf("list should print the profile table:\n%s", stdout.String())
		}
		if _, err := os.ReadFile(cfgPath); err == nil {
			t.Error("list must not create/modify the omnictx config")
		}
	})
}

func TestRunCloudAwsRegion(t *testing.T) {
	t.Run("valid region is persisted", func(t *testing.T) {
		awsListEnv(t)
		cfgPath := cloudTestConfig(t)
		var stdout, stderr strings.Builder
		if code := runCloud([]string{"aws", "region", "eu-central-1"}, &stdout, &stderr); code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stderr.String())
		}
		if data, _ := os.ReadFile(cfgPath); !strings.Contains(string(data), "aws_region: eu-central-1") {
			t.Errorf("config missing aws_region: eu-central-1:\n%s", data)
		}
	})

	t.Run("garbage region exits 2 and writes nothing", func(t *testing.T) {
		awsListEnv(t)
		cfgPath := cloudTestConfig(t)
		var stdout, stderr strings.Builder
		if code := runCloud([]string{"aws", "region", "Frankfurt"}, &stdout, &stderr); code != 2 {
			t.Fatalf("exit code = %d, want 2", code)
		}
		if !strings.Contains(stderr.String(), "usage:") {
			t.Errorf("stderr should show usage:\n%s", stderr.String())
		}
		if _, err := os.ReadFile(cfgPath); err == nil {
			t.Error("invalid region must not create/modify the omnictx config")
		}
	})

	t.Run("profile switch keeps the override", func(t *testing.T) {
		awsListEnv(t)
		cfgPath := cloudTestConfig(t)
		var stdout, stderr strings.Builder
		if code := runCloud([]string{"aws", "region", "eu-central-1"}, &stdout, &stderr); code != 0 {
			t.Fatalf("region set: exit %d", code)
		}
		if code := runCloud([]string{"aws", "prod"}, &stdout, &stderr); code != 0 {
			t.Fatalf("profile switch: exit %d (stderr: %s)", code, stderr.String())
		}
		if data, _ := os.ReadFile(cfgPath); !strings.Contains(string(data), "aws_region: eu-central-1") {
			t.Errorf("profile switch must keep the region override:\n%s", data)
		}
	})

	t.Run("auto clears the override and is idempotent", func(t *testing.T) {
		awsListEnv(t)
		cfgPath := cloudTestConfig(t)
		orig := "# keep me\naws_region: eu-central-1\naws_profile: prod\n"
		if err := os.WriteFile(cfgPath, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr strings.Builder
		for range 2 { // clearing twice is fine
			if code := runCloud([]string{"aws", "region", "auto"}, &stdout, &stderr); code != 0 {
				t.Fatalf("region auto: exit %d (stderr: %s)", code, stderr.String())
			}
		}
		data, _ := os.ReadFile(cfgPath)
		if strings.Contains(string(data), "aws_region") {
			t.Errorf("override should be gone:\n%s", data)
		}
		for _, want := range []string{"# keep me", "aws_profile: prod"} {
			if !strings.Contains(string(data), want) {
				t.Errorf("config missing %q after region auto:\n%s", want, data)
			}
		}
	})

	t.Run("region set and auto never touch the display toggles", func(t *testing.T) {
		awsListEnv(t)
		cfgPath := cloudTestConfig(t)
		if err := os.WriteFile(cfgPath, []byte("enabled: false\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr strings.Builder
		for _, arg := range []string{"eu-central-1", "auto"} {
			if code := runCloud([]string{"aws", "region", arg}, &stdout, &stderr); code != 0 {
				t.Fatalf("region %s: exit %d (stderr: %s)", arg, code, stderr.String())
			}
			if data, _ := os.ReadFile(cfgPath); !strings.Contains(string(data), "enabled: false") {
				t.Errorf("region %s must not touch enabled:\n%s", arg, data)
			}
		}
	})

	t.Run("bare print resolves the override", func(t *testing.T) {
		awsListEnv(t)
		cfgPath := cloudTestConfig(t)
		if err := os.WriteFile(cfgPath, []byte("aws_region: eu-central-1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr strings.Builder
		if code := runCloud([]string{"aws", "region"}, &stdout, &stderr); code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stderr.String())
		}
		if stdout.String() != "eu-central-1\n" {
			t.Errorf("stdout = %q, want %q", stdout.String(), "eu-central-1\n")
		}
	})

	t.Run("env wins over the override on print", func(t *testing.T) {
		awsListEnv(t)
		cfgPath := cloudTestConfig(t)
		if err := os.WriteFile(cfgPath, []byte("aws_region: eu-central-1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AWS_REGION", "us-east-1")
		var stdout, stderr strings.Builder
		if code := runCloud([]string{"aws", "region"}, &stdout, &stderr); code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if stdout.String() != "us-east-1\n" {
			t.Errorf("stdout = %q, want %q", stdout.String(), "us-east-1\n")
		}
	})

	t.Run("no resolvable region prints nothing", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "missing"))
		for _, k := range []string{"AWS_PROFILE", "AWS_VAULT", "AWS_REGION", "AWS_DEFAULT_REGION"} {
			t.Setenv(k, "")
		}
		cloudTestConfig(t)
		var stdout, stderr strings.Builder
		if code := runCloud([]string{"aws", "region"}, &stdout, &stderr); code != 0 || stdout.String() != "" {
			t.Errorf("want quiet exit 0, got code=%d out=%q", code, stdout.String())
		}
	})

	t.Run("extra argument is a usage error", func(t *testing.T) {
		awsListEnv(t)
		cloudTestConfig(t)
		var stdout, stderr strings.Builder
		if code := runCloud([]string{"aws", "region", "eu-central-1", "extra"}, &stdout, &stderr); code != 2 {
			t.Fatalf("exit code = %d, want 2", code)
		}
		if !strings.Contains(stderr.String(), "usage:") {
			t.Errorf("stderr should show usage:\n%s", stderr.String())
		}
	})
}

// Three-or-more arguments are always a usage error now that `use` is gone:
// `cloud gcp use work` is `use` (an unknown account) with a stray extra arg.
func TestRunCloudThreeArgsIsUsageError(t *testing.T) {
	for _, args := range [][]string{
		{"gcp", "use", "work"},
		{"azure", "activate", "prod"},
	} {
		cloudTestConfig(t)
		var stdout, stderr strings.Builder
		if code := runCloud(args, &stdout, &stderr); code != 2 {
			t.Fatalf("runCloud(%v) exit code = %d, want 2", args, code)
		}
		if !strings.Contains(stderr.String(), "usage:") {
			t.Errorf("runCloud(%v) stderr should show usage:\n%s", args, stderr.String())
		}
	}
}

// A non-provider first argument never takes a second argument.
func TestRunCloudNonProviderWithArgIsUsageError(t *testing.T) {
	for _, args := range [][]string{
		{"auto", "work"},
		{"none", "work"},
		{"on", "work"},
		{"off", "work"},
	} {
		cloudTestConfig(t)
		var stdout, stderr strings.Builder
		if code := runCloud(args, &stdout, &stderr); code != 2 {
			t.Fatalf("runCloud(%v) exit code = %d, want 2", args, code)
		}
		if !strings.Contains(stderr.String(), "usage:") {
			t.Errorf("runCloud(%v) stderr should show usage:\n%s", args, stderr.String())
		}
	}
}

func TestInteractiveWarnings(t *testing.T) {
	t.Run("broken omnictx config: cloud read-back warns and still answers", func(t *testing.T) {
		path := cloudTestConfig(t)
		if err := os.WriteFile(path, []byte("{ broken: [ yaml"), 0o644); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr strings.Builder
		if code := runCloud(nil, &stdout, &stderr); code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if stdout.String() != "auto\n" {
			t.Errorf("stdout = %q, want auto fallback", stdout.String())
		}
		if !strings.Contains(stderr.String(), "omnictx: warning:") {
			t.Errorf("stderr should warn about the broken config:\n%s", stderr.String())
		}
	})

	t.Run("broken azureProfile: list warns, exits 0, stdout empty", func(t *testing.T) {
		azureUseEnv(t, "azureProfile_broken.json")
		cloudTestConfig(t)
		var stdout, stderr strings.Builder
		if code := runCloud([]string{"azure", "list"}, &stdout, &stderr); code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if stdout.String() != "" {
			t.Errorf("stdout = %q, want empty", stdout.String())
		}
		if !strings.Contains(stderr.String(), "omnictx: warning:") || !strings.Contains(stderr.String(), "azureProfile.json") {
			t.Errorf("stderr should warn about azureProfile.json:\n%s", stderr.String())
		}
	})

	t.Run("kube list: broken file warned, readable one still listed", func(t *testing.T) {
		good := filepath.Join(t.TempDir(), "good")
		if err := os.WriteFile(good, []byte(kindKubeconfig), 0o600); err != nil {
			t.Fatal(err)
		}
		broken := filepath.Join("..", "..", "testdata", "kubeconfig_broken.yaml")
		t.Setenv("KUBECONFIG", broken+string(os.PathListSeparator)+good)

		var stdout, stderr strings.Builder
		if code := runKube([]string{"list"}, &stdout, &stderr); code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if !strings.Contains(stdout.String(), "kind-1") {
			t.Errorf("readable contexts must still be listed:\n%s", stdout.String())
		}
		if !strings.Contains(stderr.String(), "kubeconfig_broken.yaml") {
			t.Errorf("stderr should name the broken file:\n%s", stderr.String())
		}
	})

	t.Run("healthy sources produce no warnings", func(t *testing.T) {
		kubeTestConfig(t, kindKubeconfig)
		cloudTestConfig(t)
		var stdout, stderr strings.Builder
		if code := runKube([]string{"list"}, &stdout, &stderr); code != 0 || stderr.String() != "" {
			t.Errorf("kube list: code=%d stderr=%q, want 0 and empty", code, stderr.String())
		}
		stdout.Reset()
		stderr.Reset()
		if code := runCloud(nil, &stdout, &stderr); code != 0 || stderr.String() != "" {
			t.Errorf("cloud: code=%d stderr=%q, want 0 and empty", code, stderr.String())
		}
	})
}

// hookEnv builds a hermetic environment for runHook: AWS profiles from the
// named fixture, no kube, no ambient AWS/marker env vars, and an isolated
// omnictx config file whose content is given. It returns the config path.
func hookEnv(t *testing.T, configYAML string) string {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	abs, err := filepath.Abs(filepath.Join("..", "..", "testdata", "aws_config_named.ini"))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_CONFIG_FILE", abs)
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "missing"))
	for _, k := range []string{
		"AWS_PROFILE", "AWS_VAULT", "AWS_REGION", "AWS_DEFAULT_REGION",
		"__OMNICTX_AWS_PROFILE", "__OMNICTX_AWS_REGION",
		"OMNICTX_CLOUD", "OMNICTX_ENABLED",
	} {
		t.Setenv(k, "")
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	t.Setenv("OMNICTX_CONFIG", path)
	if configYAML != "" {
		if err := os.WriteFile(path, []byte(configYAML), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

// hookLines runs runHook and asserts the three-newline-terminated-lines
// contract, returning [profile directive, region directive, segment].
func hookLines(t *testing.T, args []string) [3]string {
	t.Helper()
	var stdout strings.Builder
	runHook(args, &stdout)
	out := stdout.String()
	if !strings.HasSuffix(out, "\n") {
		t.Fatalf("hook output must be newline-terminated: %q", out)
	}
	parts := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(parts) != 3 {
		t.Fatalf("hook must emit exactly three lines, got %d: %q", len(parts), out)
	}
	return [3]string{parts[0], parts[1], parts[2]}
}

func TestRunHook(t *testing.T) {
	t.Run("managed state produces export directives and a lag-free segment", func(t *testing.T) {
		hookEnv(t, "cloud: aws\naws_profile: prod\naws_region: eu-central-1\n")
		lines := hookLines(t, nil)
		if lines[0] != "prod" || lines[1] != "eu-central-1" {
			t.Errorf("directives = %q/%q, want prod/eu-central-1", lines[0], lines[1])
		}
		// The fixture's prod profile has region eu-west-1; the exported
		// AWS_REGION must win in the segment shipped with the directives.
		if !strings.Contains(lines[2], "prod/eu-central-1") {
			t.Errorf("segment = %q, want it to show prod/eu-central-1", lines[2])
		}
	})

	t.Run("no managed state produces empty directives", func(t *testing.T) {
		hookEnv(t, "cloud: aws\n")
		lines := hookLines(t, nil)
		if lines[0] != "" || lines[1] != "" {
			t.Errorf("directives = %q/%q, want both empty", lines[0], lines[1])
		}
		// Segment falls back to today's behavior (default profile, its region).
		if !strings.Contains(lines[2], "default/us-east-1") {
			t.Errorf("segment = %q, want default/us-east-1", lines[2])
		}
	})

	t.Run("manual export pins the session", func(t *testing.T) {
		hookEnv(t, "cloud: aws\naws_profile: prod\n")
		t.Setenv("AWS_PROFILE", "stage")
		t.Setenv("__OMNICTX_AWS_PROFILE", "prod")
		lines := hookLines(t, nil)
		if lines[0] != "" {
			t.Errorf("directive = %q, want empty (manual pin)", lines[0])
		}
		if !strings.Contains(lines[2], "stage") {
			t.Errorf("segment = %q, want the pinned stage", lines[2])
		}
	})

	t.Run("hook-owned value follows a new global switch without lag", func(t *testing.T) {
		hookEnv(t, "cloud: aws\naws_profile: prod\n")
		t.Setenv("AWS_PROFILE", "dev")
		t.Setenv("__OMNICTX_AWS_PROFILE", "dev")
		lines := hookLines(t, nil)
		if lines[0] != "prod" {
			t.Errorf("directive = %q, want prod", lines[0])
		}
		if !strings.Contains(lines[2], "prod") || strings.Contains(lines[2], "dev") {
			t.Errorf("segment = %q, want prod (not the stale dev)", lines[2])
		}
	})

	t.Run("cleared global state unsets only hook-owned values", func(t *testing.T) {
		hookEnv(t, "cloud: aws\n")
		t.Setenv("AWS_PROFILE", "prod")
		t.Setenv("__OMNICTX_AWS_PROFILE", "prod")
		lines := hookLines(t, nil)
		if lines[0] != "-" {
			t.Errorf("directive = %q, want the unset marker", lines[0])
		}
		// The segment reflects the unset: back to the default profile.
		if !strings.Contains(lines[2], "default") {
			t.Errorf("segment = %q, want default after the unset", lines[2])
		}
	})

	t.Run("aws-vault session is untouched", func(t *testing.T) {
		hookEnv(t, "cloud: aws\naws_profile: dev\naws_region: eu-central-1\n")
		t.Setenv("AWS_VAULT", "prod-admin")
		lines := hookLines(t, nil)
		if lines[0] != "" || lines[1] != "" {
			t.Errorf("directives = %q/%q, want both empty under aws-vault", lines[0], lines[1])
		}
	})

	// The mute silences only the display: the segment line goes empty while
	// the directives keep flowing, so an AWS switch takes effect under the
	// mute exactly like gcp/azure/kube switches do.
	t.Run("disabled empties only the segment line", func(t *testing.T) {
		hookEnv(t, "enabled: false\naws_profile: prod\naws_region: eu-central-1\n")
		if lines := hookLines(t, nil); lines != [3]string{"prod", "eu-central-1", ""} {
			t.Errorf("lines = %q, want directives with an empty segment", lines)
		}
		hookEnv(t, "aws_profile: prod\n")
		t.Setenv("OMNICTX_ENABLED", "false")
		if lines := hookLines(t, nil); lines != [3]string{"prod", "", ""} {
			t.Errorf("OMNICTX_ENABLED=false: lines = %q, want the profile directive with an empty segment", lines)
		}
	})

	t.Run("broken config degrades to empty directives and no writes", func(t *testing.T) {
		path := hookEnv(t, "{ broken: [ yaml")
		lines := hookLines(t, nil)
		if lines[0] != "" || lines[1] != "" {
			t.Errorf("directives = %q/%q, want both empty", lines[0], lines[1])
		}
		if data, _ := os.ReadFile(path); string(data) != "{ broken: [ yaml" {
			t.Errorf("hook must never write the config file:\n%s", data)
		}
	})

	t.Run("bad flag degrades to three empty lines", func(t *testing.T) {
		hookEnv(t, "aws_profile: prod\n")
		if lines := hookLines(t, []string{"--definitely-not-a-flag"}); lines != [3]string{"", "", ""} {
			t.Errorf("lines = %q, want all empty on a parse error", lines)
		}
	})
}

// The render path must stay absolutely silent on stderr even when every
// source is broken — the core invariant is untouched by interactive warnings.
func TestRenderStaysSilentOnBrokenSources(t *testing.T) {
	cfgPath := cloudTestConfig(t)
	if err := os.WriteFile(cfgPath, []byte("{ broken: [ yaml"), 0o644); err != nil {
		t.Fatal(err)
	}
	azureUseEnv(t, "azureProfile_broken.json")
	t.Setenv("KUBECONFIG", filepath.Join("..", "..", "testdata", "kubeconfig_broken.yaml"))

	// Capture both std streams around the real render path.
	oldOut, oldErr := os.Stdout, os.Stderr
	rOut, wOut, _ := os.Pipe()
	rErr, wErr, _ := os.Pipe()
	os.Stdout, os.Stderr = wOut, wErr
	runRender(nil)
	_ = wOut.Close()
	_ = wErr.Close()
	os.Stdout, os.Stderr = oldOut, oldErr

	errOut, _ := io.ReadAll(rErr)
	_, _ = io.ReadAll(rOut)
	if len(errOut) != 0 {
		t.Errorf("render wrote to stderr: %q", errOut)
	}
}
