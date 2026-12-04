package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type delegatedInstallerResult struct {
	Schema    int                                 `json:"schema"`
	Name      string                              `json:"name"`
	Version   string                              `json:"version"`
	Operation string                              `json:"operation"`
	Kind      string                              `json:"kind"`
	Setup     []delegatedInstallerSetup           `json:"setup"`
	Targets   map[string]delegatedInstallerTarget `json:"targets"`
	Warnings  []string                            `json:"warnings"`
}

type delegatedInstallerSetup struct {
	Kind        string `json:"kind"`
	Executable  string `json:"executable"`
	Remediation string `json:"remediation"`
}

type delegatedInstallerTarget struct {
	Files   []delegatedInstallerFile    `json:"files"`
	Removed []delegatedInstallerRemoval `json:"removed"`
}

type delegatedInstallerFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256,omitempty"`
}

type delegatedInstallerRemoval struct {
	Path string `json:"path"`
}

func TestDelegatedInstallerPlanReportsSetupWhenToolsMissing(t *testing.T) {
	result := runDelegatedInstallerScript(t, []string{"--plan", "--target", "all", "--json"}, []string{"PATH=" + t.TempDir()})
	if result.Schema != 1 || result.Name != "delegate" || result.Operation != "plan" || result.Kind != "delegated" {
		t.Fatalf("unexpected delegated result: %#v", result)
	}
	for _, target := range []string{"tools", "claude", "codex", "agy"} {
		if _, ok := result.Targets[target]; !ok {
			t.Fatalf("target %q missing from %#v", target, result.Targets)
		}
	}
	setup := map[string]bool{}
	for _, requirement := range result.Setup {
		if requirement.Kind == "executable" {
			setup[requirement.Executable] = true
		}
	}
	if !setup["agentbus"] || setup["go"] {
		t.Fatalf("setup = %#v, want agentbus and not go", result.Setup)
	}
}

func TestDelegatedInstallerDoesNotConfigureHostExecution(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	calls := filepath.Join(t.TempDir(), "agentbus-calls")
	agentbus := filepath.Join(binDir, "agentbus")
	if err := os.WriteFile(agentbus, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" >> \"$AGENTBUS_ARGS_FILE\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := []string{"HOME=" + home, "AGENTBUS_ARGS_FILE=" + calls, "PATH=" + binDir + string(os.PathListSeparator) + "/bin:/usr/bin"}
	for _, operation := range []string{"--plan", "--install", "--uninstall"} {
		result := runDelegatedInstallerScript(t, []string{operation, "--target", "codex", "--json", "--install-root", home}, env)
		for _, warning := range result.Warnings {
			if strings.Contains(strings.ToLower(warning), "sandbox") || strings.Contains(warning, "configure-codex") {
				t.Fatalf("%s: unexpected configuration warning %q", operation, warning)
			}
		}
	}
	if _, err := os.Stat(calls); !os.IsNotExist(err) {
		t.Fatalf("installer invoked agentbus: %v", err)
	}
}

func TestDelegatedInstallerCodexInstallDecodeAndUninstall(t *testing.T) {
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(tmp, "root")
	codexHome := filepath.Join(root, ".codex")
	env := []string{"CODEX_HOME=" + codexHome}
	for _, retired := range expectedRetiredSkillNames("codex") {
		path := filepath.Join(codexHome, "skills", retired, "SKILL.md")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("retired"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	installed := runDelegatedInstallerScript(t, []string{"--install", "--target", "codex", "--json", "--install-root", root}, env)
	if containsInstallerWarning(installed.Warnings, "staged install root") {
		t.Fatalf("staged install warning = %#v, want no staged-root warning", installed.Warnings)
	}
	codexTarget := installed.Targets["codex"]
	if len(codexTarget.Files) != 1 {
		t.Fatalf("codex files = %d, want 1: %#v", len(codexTarget.Files), codexTarget.Files)
	}
	if len(codexTarget.Removed) != len(expectedRetiredSkillNames("codex")) {
		t.Fatalf("codex removed = %d: %#v", len(codexTarget.Removed), codexTarget.Removed)
	}
	var skillPath string
	retiredRemovals := map[string]bool{}
	for _, file := range codexTarget.Files {
		if !strings.HasPrefix(file.Path, root+string(os.PathSeparator)) {
			t.Fatalf("installed path %q escapes install root %q", file.Path, root)
		}
		if strings.Contains(file.Path, "__colon__") {
			t.Fatalf("installed path %q was not colon-decoded", file.Path)
		}
		if file.SHA256 == "" {
			t.Fatalf("installed file %q missing sha256", file.Path)
		}
		if filepath.Base(filepath.Dir(file.Path)) == "delegate" {
			skillPath = file.Path
		}
	}
	for _, removal := range codexTarget.Removed {
		retiredRemovals[filepath.Base(filepath.Dir(removal.Path))] = true
	}
	if skillPath == "" {
		t.Fatalf("delegate skill missing from %#v", codexTarget.Files)
	}
	for _, retired := range expectedRetiredSkillNames("codex") {
		if !retiredRemovals[retired] {
			t.Fatalf("retired removal %q missing from %#v", retired, codexTarget.Removed)
		}
		if _, err := os.Stat(filepath.Join(codexHome, "skills", retired)); !os.IsNotExist(err) {
			t.Fatalf("retired skill %q remains after install: %v", retired, err)
		}
	}
	raw, err := os.ReadFile(skillPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) == 0 {
		t.Fatalf("%s is empty", skillPath)
	}

	uninstalled := runDelegatedInstallerScript(t, []string{"--uninstall", "--target", "codex", "--json", "--install-root", root}, env)
	if len(uninstalled.Targets["codex"].Files) != 1 {
		t.Fatalf("uninstall files = %#v", uninstalled.Targets["codex"].Files)
	}
	if len(uninstalled.Targets["codex"].Removed) != len(expectedRetiredSkillNames("codex")) {
		t.Fatalf("uninstall removed = %#v", uninstalled.Targets["codex"].Removed)
	}
	if _, err := os.Stat(filepath.Dir(skillPath)); !os.IsNotExist(err) {
		t.Fatalf("delegate directory still exists or stat failed unexpectedly: %v", err)
	}
}

func TestDelegatedInstallerStagedCodexInstallIgnoresEscapingCodexHome(t *testing.T) {
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(tmp, "stage")
	outsideCodexHome := filepath.Join(tmp, "outside-codex")
	escapingCodexHome := root + string(os.PathSeparator) + ".." + string(os.PathSeparator) + filepath.Base(outsideCodexHome)
	sentinel := filepath.Join(outsideCodexHome, "skills", "delegate:setup", "sentinel")
	if err := os.MkdirAll(filepath.Dir(sentinel), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sentinel, []byte("sentinel"), 0o644); err != nil {
		t.Fatal(err)
	}

	installed := runDelegatedInstallerScript(t, []string{"--install", "--target", "codex", "--json", "--install-root", root}, []string{"CODEX_HOME=" + escapingCodexHome})
	files := installed.Targets["codex"].Files
	if len(files) != 1 {
		t.Fatalf("codex files = %#v", files)
	}
	wantSkillPath := filepath.Join(root, ".codex", "skills", "delegate", "SKILL.md")
	if files[0].Path != wantSkillPath {
		t.Fatalf("staged codex skill path = %q, want %q", files[0].Path, wantSkillPath)
	}
	if _, err := os.Stat(wantSkillPath); err != nil {
		t.Fatalf("staged codex skill missing at %q: %v", wantSkillPath, err)
	}
	if got, err := os.ReadFile(sentinel); err != nil || string(got) != "sentinel" {
		t.Fatalf("outside sentinel = %q, %v; want untouched sentinel", got, err)
	}
}

func TestDelegatedInstallerPlanShowsLegacyRemovals(t *testing.T) {
	root := filepath.Join(t.TempDir(), "root")
	codexHome := filepath.Join(root, "codex-home")
	result := runDelegatedInstallerScript(t, []string{"--plan", "--target", "codex", "--json", "--install-root", root}, []string{"CODEX_HOME=" + codexHome})
	files := result.Targets["codex"].Files
	if len(files) != 1 {
		t.Fatalf("plan files = %#v", files)
	}
	removed := result.Targets["codex"].Removed
	if len(removed) != len(expectedRetiredSkillNames("codex")) {
		t.Fatalf("plan removed = %#v", removed)
	}
	for _, retired := range expectedRetiredSkillNames("codex") {
		found := false
		for _, removal := range removed {
			if filepath.Base(filepath.Dir(removal.Path)) == retired {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("plan did not identify retired removal %q: %#v", retired, removed)
		}
	}
}

func containsInstallerWarning(warnings []string, want string) bool {
	for _, warning := range warnings {
		if strings.Contains(warning, want) {
			return true
		}
	}
	return false
}

func expectedRetiredSkillNames(target string) []string {
	names := []string{
		"delegate:setup",
		"delegate:status",
		"delegate:result",
		"delegate:cancel",
		"delegate:config",
		"delegate:rescue:claude",
		"delegate:rescue:codex",
		"delegate:rescue:cursor",
		"delegate:review:claude",
		"delegate:review:codex",
		"delegate:review:cursor",
		"delegate:adversarial-review:claude",
		"delegate:adversarial-review:codex",
		"delegate:adversarial-review:cursor",
	}
	if target == "claude" {
		return append(names,
			"codex:rescue",
			"codex:review",
			"codex:adversarial-review",
			"codex:status",
			"codex:result",
			"codex:cancel",
		)
	}
	return append(names,
		"claude:rescue",
		"claude:review",
		"claude:adversarial-review",
		"claude:status",
		"claude:result",
		"claude:cancel",
	)
}

func TestDelegatedInstallerToolsInstallBuildsDelegate(t *testing.T) {
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(tmp, "root")
	gocache := privateTmpDir(t, "delegate-gocache-*")
	gomodcache := privateTmpDir(t, "delegate-gomodcache-*")
	warmDelegateModuleCache(t, gomodcache, gocache)
	env := []string{
		"GOCACHE=" + gocache,
		"GOMODCACHE=" + gomodcache,
		"GOPROXY=off",
		"GOSUMDB=off",
		"GOFLAGS=-modcacherw",
		"DELEGATE_INSTALL_FROM=source",
	}

	installed := runDelegatedInstallerScript(t, []string{"--install", "--target", "tools", "--json", "--install-root", root}, env)
	versionBytes, err := os.ReadFile(filepath.Join("..", "..", "VERSION"))
	if err != nil {
		t.Fatalf("read VERSION: %v", err)
	}
	expectedVersion := strings.TrimSpace(string(versionBytes))
	if installed.Version != expectedVersion {
		t.Fatalf("installer version = %q, want %s", installed.Version, expectedVersion)
	}
	toolsTarget := installed.Targets["tools"]
	if len(toolsTarget.Files) != 1 {
		t.Fatalf("tools files = %d, want 1: %#v", len(toolsTarget.Files), toolsTarget.Files)
	}
	toolFile := toolsTarget.Files[0]
	wantPath := filepath.Join(root, ".local", "bin", "delegate")
	if toolFile.Path != wantPath {
		t.Fatalf("tool path = %q, want %q", toolFile.Path, wantPath)
	}
	if _, err := hex.DecodeString(toolFile.SHA256); err != nil || len(toolFile.SHA256) != 64 {
		t.Fatalf("tool sha256 = %q, want 64 hex chars (decode err %v)", toolFile.SHA256, err)
	}
	raw, err := os.ReadFile(wantPath)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	if got := hex.EncodeToString(sum[:]); got != toolFile.SHA256 {
		t.Fatalf("reported sha256 = %q, computed %q", toolFile.SHA256, got)
	}
	cmd := exec.Command(wantPath, "version")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("staged delegate version failed: %v\n%s", err, out)
	}
	if got, want := string(out), "delegate "+expectedVersion+"\n"; got != want {
		t.Fatalf("staged delegate version = %q, want %q", got, want)
	}
}

func runDelegatedInstallerScript(t *testing.T, args, extraEnv []string) delegatedInstallerResult {
	t.Helper()
	script, err := filepath.Abs(filepath.Join("..", "..", "install-skill.sh"))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/bash", append([]string{script}, args...)...)
	cmd.Dir = filepath.Join("..", "..")
	cmd.Env = append(os.Environ(), extraEnv...)
	out, err := cmd.Output()
	if err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			t.Fatalf("installer failed: %v\nstdout:\n%s\nstderr:\n%s", err, out, exit.Stderr)
		}
		t.Fatal(err)
	}
	var result delegatedInstallerResult
	if err := json.Unmarshal(out, &result); err != nil {
		t.Fatalf("installer output is not JSON: %v\n%s", err, out)
	}
	return result
}

func privateTmpDir(t *testing.T, pattern string) string {
	t.Helper()
	base := "/private/tmp"
	if info, err := os.Stat(base); err != nil || !info.IsDir() {
		base = os.TempDir()
	}
	dir, err := os.MkdirTemp(base, pattern)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func warmDelegateModuleCache(t *testing.T, gomodcache, gocache string) {
	t.Helper()
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	// The enclosing test has already compiled these dependencies. Use its
	// module download cache as a file proxy before trying the configured proxy,
	// so an isolated installer cache can be warmed without network access.
	cacheOut, err := exec.Command("go", "env", "GOMODCACHE").Output()
	if err != nil {
		t.Fatalf("locate source module cache: %v", err)
	}
	proxyOut, err := exec.Command("go", "env", "GOPROXY").Output()
	if err != nil {
		t.Fatalf("locate configured module proxy: %v", err)
	}
	cacheProxy := (&url.URL{Scheme: "file", Path: filepath.Join(strings.TrimSpace(string(cacheOut)), "cache", "download")}).String()
	proxy := cacheProxy + "," + strings.TrimSpace(string(proxyOut))
	// Populate only the staged CLI's build dependencies, not unrelated
	// dependencies of tests in other modules.
	cmd := exec.Command("go", "list", "-mod=readonly", "-deps", "./cmd/delegate")
	cmd.Dir = repoRoot
	cmd.Env = append(os.Environ(),
		"GOCACHE="+gocache,
		"GOMODCACHE="+gomodcache,
		"GOFLAGS=-modcacherw",
		"GOPROXY="+proxy,
	)
	out, err := cmd.CombinedOutput()
	if err == nil {
		return
	}
	t.Fatalf("warm module cache for offline installer test: %v\n%s", err, strings.TrimSpace(string(out)))
}

func TestDelegatedInstallerAgyInstallAndUninstall(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	installed := runDelegatedInstallerScript(t, []string{"--install", "--target", "agy", "--json", "--install-root", root}, nil)
	want := filepath.Join(root, ".gemini", "config", "skills", "delegate", "SKILL.md")
	agy := installed.Targets["agy"]
	if len(installed.Targets) != 1 || len(agy.Files) != 1 || agy.Files[0].Path != want || agy.Files[0].SHA256 == "" {
		t.Fatalf("agy install targets = %#v", installed.Targets)
	}
	if len(agy.Removed) != 0 {
		t.Fatalf("agy removed = %#v, want none", agy.Removed)
	}
	body, err := os.ReadFile(want)
	if err != nil {
		t.Fatalf("agy skill missing: %v", err)
	}
	parts := strings.SplitN(string(body), "---\n", 3)
	if len(parts) != 3 || parts[0] != "" {
		t.Fatalf("agy skill has no frontmatter:\n%s", body)
	}
	var keys []string
	for _, line := range strings.Split(strings.TrimSpace(parts[1]), "\n") {
		if line != "" && line[0] != ' ' && line[0] != '\t' {
			keys = append(keys, strings.SplitN(line, ":", 2)[0])
		}
	}
	if strings.Join(keys, ",") != "name,description" {
		t.Fatalf("agy frontmatter keys = %v, want [name description]", keys)
	}
	removed := runDelegatedInstallerScript(t, []string{"--uninstall", "--target", "agy", "--json", "--install-root", root}, nil)
	agyRemoved := removed.Targets["agy"]
	if removed.Operation != "uninstall" || len(removed.Targets) != 1 || len(agyRemoved.Files) != 1 || agyRemoved.Files[0].Path != want || agyRemoved.Removed == nil || len(agyRemoved.Removed) != 0 {
		t.Fatalf("agy uninstall manifest = %#v", removed)
	}
	if _, err := os.Stat(filepath.Dir(want)); !os.IsNotExist(err) {
		t.Fatalf("agy skill dir still present after uninstall: %v", err)
	}
}

func writeFakeDelegateRelease(t *testing.T, version string, binary []byte, checksumOverride string) string {
	t.Helper()
	asset := "delegate_" + unameValue(t, "-s") + "_" + releaseArch(unameValue(t, "-m")) + ".tar.gz"
	base := t.TempDir()
	dir := filepath.Join(base, "v"+version)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "delegate"), binary, 0o755); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(dir, asset)
	if out, err := exec.Command("tar", "-czf", archive, "-C", src, "delegate").CombinedOutput(); err != nil {
		t.Fatalf("tar: %v: %s", err, out)
	}
	sum := checksumOverride
	if sum == "" {
		raw, err := os.ReadFile(archive)
		if err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256(raw)
		sum = hex.EncodeToString(digest[:])
	}
	if err := os.WriteFile(filepath.Join(dir, "checksums.txt"), []byte(sum+"  "+asset+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return "file://" + base
}

func unameValue(t *testing.T, flag string) string {
	t.Helper()
	out, err := exec.Command("uname", flag).Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

func releaseArch(arch string) string {
	switch arch {
	case "aarch64":
		return "arm64"
	case "amd64":
		return "x86_64"
	default:
		return arch
	}
}

func installerVersion(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "VERSION"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(raw))
}

func TestDelegatedInstallerInstallsVerifiedReleaseBinaryWithoutGo(t *testing.T) {
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(tmp, "root")
	binary := []byte("#!/bin/sh\necho release-delegate\n")
	env := []string{
		"PATH=/usr/bin:/bin",
		"DELEGATE_RELEASE_BASE_URL=" + writeFakeDelegateRelease(t, installerVersion(t), binary, ""),
	}
	installed := runDelegatedInstallerScript(t, []string{"--install", "--target", "tools", "--json", "--install-root", root}, env)
	got, err := os.ReadFile(filepath.Join(root, ".local", "bin", "delegate"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(binary) {
		t.Fatalf("installed binary = %q, want release binary", got)
	}
	if containsInstallerWarning(installed.Warnings, "built from source") {
		t.Fatalf("warnings = %#v, want release install", installed.Warnings)
	}
}

func TestDelegatedInstallerRejectsReleaseChecksumMismatch(t *testing.T) {
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(tmp, "root")
	script, err := filepath.Abs(filepath.Join("..", "..", "install-skill.sh"))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/bash", script, "--install", "--target", "tools", "--json", "--install-root", root)
	cmd.Env = append(os.Environ(),
		"PATH=/usr/bin:/bin",
		"DELEGATE_RELEASE_BASE_URL="+writeFakeDelegateRelease(t, installerVersion(t), []byte("binary"), strings.Repeat("0", 64)),
	)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("install succeeded despite checksum mismatch: %s", out)
	}
	if !strings.Contains(string(out), "checksum mismatch") {
		t.Fatalf("output = %q, want checksum mismatch", out)
	}
	if _, statErr := os.Stat(filepath.Join(root, ".local", "bin", "delegate")); !os.IsNotExist(statErr) {
		t.Fatalf("binary installed despite checksum mismatch: %v", statErr)
	}
}
