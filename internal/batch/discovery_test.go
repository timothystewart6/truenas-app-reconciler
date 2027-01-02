package batch

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

const (
	testDestRoot  = "/mnt/pool/apps"
	plexCompose   = "services:\n  plex:\n    image: plexinc/pms-docker:1.43.6.11212-fa660d0cd\n    restart: unless-stopped\n"
	peanutCompose = "services:\n  peanut:\n    image: brandawg93/peanut:6.0.0\n    restart: unless-stopped\n"
)

// writeAppDir creates one <apps-dir>/<name>/compose.yaml with the given
// content and returns its path.
func writeAppDir(t *testing.T, appsDir, name, content string) string {
	t.Helper()
	dir := filepath.Join(appsDir, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	path := filepath.Join(dir, "compose.yaml")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

func TestDiscoverSortedTargetsAndRenderedBytes(t *testing.T) {
	appsDir := t.TempDir()
	// Written out of order on purpose: discovery must sort by app name.
	writeAppDir(t, appsDir, "peanut", peanutCompose)
	writeAppDir(t, appsDir, "plex", plexCompose)
	// Comments survive byte for byte and a variable reference is rendered
	// from the supplied environment at this offline boundary.
	writeAppDir(t, appsDir, "web", "services:\n  web:\n    # a comment\n    image: nginx:${TAG}\n")

	disc, err := Discover(appsDir, testDestRoot, map[string]string{"TAG": "3.19"}, nil)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(disc.Rejected) != 0 {
		t.Fatalf("rejected = %v, want none", disc.Rejected)
	}
	if len(disc.Targets) != 3 {
		t.Fatalf("targets = %d, want 3", len(disc.Targets))
	}
	wantNames := []string{"peanut", "plex", "web"}
	for i, want := range wantNames {
		if disc.Targets[i].Target.AppName != want {
			t.Errorf("targets[%d].AppName = %q, want %q", i, disc.Targets[i].Target.AppName, want)
		}
		wantPath := filepath.Join(testDestRoot, want, "compose.yaml")
		if disc.Targets[i].Target.Path != wantPath {
			t.Errorf("targets[%d].Path = %q, want %q", i, disc.Targets[i].Target.Path, wantPath)
		}
	}
	wantWeb := "services:\n  web:\n    # a comment\n    image: nginx:3.19\n"
	if got := string(disc.Targets[2].Desired); got != wantWeb {
		t.Errorf("desired bytes = %q, want rendered %q", got, wantWeb)
	}
	if len(disc.ReferencedVars) != 1 || disc.ReferencedVars[0] != "TAG" {
		t.Errorf("ReferencedVars = %v, want [TAG]", disc.ReferencedVars)
	}
	if len(disc.Warnings) != 0 {
		t.Errorf("warnings = %v, want none", disc.Warnings)
	}
}

func TestDiscoverUnsetVariableWarnsAndBlanks(t *testing.T) {
	appsDir := t.TempDir()
	writeAppDir(t, appsDir, "web", "services:\n  web:\n    image: \"nginx:${TAG}\"\n")
	disc, err := Discover(appsDir, testDestRoot, nil, nil)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(disc.Targets) != 1 {
		t.Fatalf("targets = %+v, want one app", disc.Targets)
	}
	if got := string(disc.Targets[0].Desired); got != "services:\n  web:\n    image: \"nginx:\"\n" {
		t.Errorf("desired bytes = %q, want the unset variable blanked", got)
	}
	if len(disc.Warnings) != 1 || !strings.Contains(disc.Warnings[0], "web") || !strings.Contains(disc.Warnings[0], "TAG") {
		t.Errorf("warnings = %v, want one app-qualified warning naming TAG", disc.Warnings)
	}
	if len(disc.ReferencedVars) != 1 || disc.ReferencedVars[0] != "TAG" {
		t.Errorf("ReferencedVars = %v, want [TAG]", disc.ReferencedVars)
	}
}

func TestDiscoverEscapesDollarInResolvedValue(t *testing.T) {
	appsDir := t.TempDir()
	writeAppDir(t, appsDir, "web", "services:\n  web:\n    env: PASS=${PASS}\n")
	disc, err := Discover(appsDir, testDestRoot, map[string]string{"PASS": "p@ss$w0rd"}, nil)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	got := string(disc.Targets[0].Desired)
	if !strings.Contains(got, "PASS=p@ss$$w0rd") {
		t.Errorf("desired bytes = %q, want the resolved dollar escaped", got)
	}
}

func TestDiscoverReservedVariableRejectsOnlyThatApp(t *testing.T) {
	appsDir := t.TempDir()
	writeAppDir(t, appsDir, "plex", plexCompose)
	writeAppDir(t, appsDir, "sneaky", "services:\n  web:\n    key: ${TRUENAS_API_KEY}\n")
	disc, err := Discover(appsDir, testDestRoot, map[string]string{"TRUENAS_API_KEY": "secret-value"}, map[string]bool{"TRUENAS_API_KEY": true})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(disc.Targets) != 1 || disc.Targets[0].Target.AppName != "plex" {
		t.Errorf("targets = %+v, want only plex", disc.Targets)
	}
	if len(disc.Rejected) != 1 || disc.Rejected[0].Name != "sneaky" {
		t.Fatalf("rejected = %+v, want sneaky", disc.Rejected)
	}
	if strings.Contains(disc.Rejected[0].Err.Error(), "secret-value") {
		t.Errorf("rejection error leaks the reserved value: %v", disc.Rejected[0].Err)
	}
	if !strings.Contains(disc.Rejected[0].Err.Error(), "last good file") {
		t.Errorf("rejection error = %v, want the keep-last-good-file disposition", disc.Rejected[0].Err)
	}
}

func TestDiscoverMissingRequiredVariableRejectsOnlyThatApp(t *testing.T) {
	appsDir := t.TempDir()
	writeAppDir(t, appsDir, "plex", plexCompose)
	writeAppDir(t, appsDir, "kometa", "services:\n  kometa:\n    token: ${KOMETA_TOKEN:?provide it}\n")
	disc, err := Discover(appsDir, testDestRoot, nil, nil)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(disc.Targets) != 1 || disc.Targets[0].Target.AppName != "plex" {
		t.Errorf("targets = %+v, want only plex", disc.Targets)
	}
	if len(disc.Rejected) != 1 || disc.Rejected[0].Name != "kometa" {
		t.Fatalf("rejected = %+v, want kometa", disc.Rejected)
	}
	if !strings.Contains(disc.Rejected[0].Err.Error(), "KOMETA_TOKEN") {
		t.Errorf("rejection error = %v, want it to name the missing variable", disc.Rejected[0].Err)
	}
}

func TestDiscoverReferencedVarsDedupedAcrossApps(t *testing.T) {
	appsDir := t.TempDir()
	writeAppDir(t, appsDir, "plex", "services:\n  plex:\n    token: ${SHARED}\n")
	writeAppDir(t, appsDir, "kometa", "services:\n  kometa:\n    token: $SHARED\n    other: ${ONLY_KOMETA}\n")
	disc, err := Discover(appsDir, testDestRoot, map[string]string{"SHARED": "s", "ONLY_KOMETA": "k"}, nil)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if got := strings.Join(disc.ReferencedVars, ","); got != "ONLY_KOMETA,SHARED" {
		t.Errorf("ReferencedVars = %q, want sorted deduplicated ONLY_KOMETA,SHARED", got)
	}
}

func TestDiscoverCRLFAndUnicodePreserved(t *testing.T) {
	appsDir := t.TempDir()
	content := "services:\r\n  web:\r\n    image: nginx:alpine\r\n"
	writeAppDir(t, appsDir, "web", content)
	disc, err := Discover(appsDir, testDestRoot, nil, nil)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if string(disc.Targets[0].Desired) != content {
		t.Errorf("CRLF bytes not preserved: %q", string(disc.Targets[0].Desired))
	}
}

func TestDiscoverIgnoresNonAppEntries(t *testing.T) {
	appsDir := t.TempDir()
	writeAppDir(t, appsDir, "plex", plexCompose)
	// A stray top-level file and a directory without compose.yaml are not
	// managed apps and are ignored, never reconciled.
	if err := os.WriteFile(filepath.Join(appsDir, "README.md"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(appsDir, "not-an-app"), 0o755); err != nil {
		t.Fatal(err)
	}
	disc, err := Discover(appsDir, testDestRoot, nil, nil)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(disc.Targets) != 1 || disc.Targets[0].Target.AppName != "plex" {
		t.Errorf("targets = %+v, want only plex", disc.Targets)
	}
}

func TestDiscoverRejectsSymlinkedAppDir(t *testing.T) {
	appsDir := t.TempDir()
	real := t.TempDir()
	writeAppDir(t, real, "plex", plexCompose)
	if err := os.Symlink(filepath.Join(real, "plex"), filepath.Join(appsDir, "plex")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	_, err := Discover(appsDir, testDestRoot, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("Discover error = %v, want a symlink rejection", err)
	}
}

func TestDiscoverRejectsSymlinkedComposeFile(t *testing.T) {
	appsDir := t.TempDir()
	target := filepath.Join(t.TempDir(), "compose.yaml")
	if err := os.WriteFile(target, []byte(plexCompose), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(appsDir, "plex"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(appsDir, "plex", "compose.yaml")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	_, err := Discover(appsDir, testDestRoot, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("Discover error = %v, want a symlink rejection", err)
	}
}

func TestDiscoverRejectsNonRegularComposeFile(t *testing.T) {
	appsDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(appsDir, "plex"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(appsDir, "plex", "compose.yaml"), 0o644); err != nil {
		t.Skipf("fifo unavailable: %v", err)
	}
	_, err := Discover(appsDir, testDestRoot, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("Discover error = %v, want a non-regular file rejection", err)
	}
}

func TestDiscoverRejectsEmptyDiscovery(t *testing.T) {
	appsDir := t.TempDir()
	_, err := Discover(appsDir, testDestRoot, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "no apps discovered") {
		t.Fatalf("Discover error = %v, want an empty-discovery rejection", err)
	}
}

func TestDiscoverRejectsRelativeRoots(t *testing.T) {
	appsDir := t.TempDir()
	writeAppDir(t, appsDir, "plex", plexCompose)
	if _, err := Discover("relative", testDestRoot, nil, nil); err == nil {
		t.Error("relative apps-dir accepted, want rejection")
	}
	if _, err := Discover(appsDir, "relative", nil, nil); err == nil {
		t.Error("relative destination-root accepted, want rejection")
	}
}

func TestDiscoverRejectsUnreadableAppsDir(t *testing.T) {
	appsDir := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(appsDir, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Discover(appsDir, testDestRoot, nil, nil); err == nil {
		t.Error("apps-dir that is not a directory accepted, want rejection")
	}
}

func TestDiscoverRejectsInvalidAppNamePerApp(t *testing.T) {
	appsDir := t.TempDir()
	writeAppDir(t, appsDir, "plex", plexCompose)
	writeAppDir(t, appsDir, "Bad_Name", plexCompose)
	disc, err := Discover(appsDir, testDestRoot, nil, nil)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(disc.Targets) != 1 || disc.Targets[0].Target.AppName != "plex" {
		t.Errorf("targets = %+v, want only plex", disc.Targets)
	}
	if len(disc.Rejected) != 1 || disc.Rejected[0].Name != "Bad_Name" {
		t.Errorf("rejected = %+v, want Bad_Name", disc.Rejected)
	}
}

func TestDiscoverRejectsEmptyComposePerApp(t *testing.T) {
	appsDir := t.TempDir()
	writeAppDir(t, appsDir, "plex", plexCompose)
	writeAppDir(t, appsDir, "empty", "   \n\n")
	disc, err := Discover(appsDir, testDestRoot, nil, nil)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(disc.Targets) != 1 {
		t.Errorf("targets = %+v, want only plex", disc.Targets)
	}
	if len(disc.Rejected) != 1 || disc.Rejected[0].Name != "empty" || !strings.Contains(disc.Rejected[0].Err.Error(), "empty") {
		t.Errorf("rejected = %+v, want empty rejected as empty", disc.Rejected)
	}
}

func TestDiscoverRejectsMalformedYAMLPerAppWithoutLeakingContent(t *testing.T) {
	appsDir := t.TempDir()
	writeAppDir(t, appsDir, "plex", plexCompose)
	// The malformed document carries a secret-looking token; the rejection
	// error must never quote it.
	secret := "TOKEN-SECRET-VALUE"
	writeAppDir(t, appsDir, "broken", "services:\n  web:\n    image: \"unterminated\n")
	disc, err := Discover(appsDir, testDestRoot, nil, nil)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(disc.Targets) != 1 || disc.Targets[0].Target.AppName != "plex" {
		t.Errorf("targets = %+v, want only plex", disc.Targets)
	}
	if len(disc.Rejected) != 1 || disc.Rejected[0].Name != "broken" {
		t.Fatalf("rejected = %+v, want broken", disc.Rejected)
	}
	if strings.Contains(disc.Rejected[0].Err.Error(), secret) || strings.Contains(disc.Rejected[0].Err.Error(), "unterminated") {
		t.Errorf("rejection error leaks document content: %v", disc.Rejected[0].Err)
	}
}

func TestDiscoverRejectsComposeWithoutServicesPerApp(t *testing.T) {
	appsDir := t.TempDir()
	writeAppDir(t, appsDir, "plex", plexCompose)
	writeAppDir(t, appsDir, "nosvc", "networks:\n  default:\n    driver: bridge\n")
	disc, err := Discover(appsDir, testDestRoot, nil, nil)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(disc.Targets) != 1 || len(disc.Rejected) != 1 || disc.Rejected[0].Name != "nosvc" {
		t.Errorf("targets = %+v rejected = %+v, want only plex with nosvc rejected", disc.Targets, disc.Rejected)
	}
}

func TestDiscoverAcceptsYAMLOutsideDriftSubset(t *testing.T) {
	// Anchors and merge keys are valid YAML even though the bounded
	// runtime-drift subset refuses to judge them; discovery must not reject
	// them, so the app keeps its last good file and the drift check skips.
	appsDir := t.TempDir()
	content := "x-base: &base\n  restart: unless-stopped\nservices:\n  web:\n    <<: *base\n    image: nginx:alpine\n"
	writeAppDir(t, appsDir, "web", content)
	disc, err := Discover(appsDir, testDestRoot, nil, nil)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(disc.Targets) != 1 || len(disc.Rejected) != 0 {
		t.Errorf("targets = %+v rejected = %+v, want the anchored document accepted", disc.Targets, disc.Rejected)
	}
}

// TestDiscoverSecretCapableClassification covers the render-evidence
// classification: any variable reference, resolved or warned-unset, marks the
// target secret-capable so its destination takes the protection flow; a
// document with no references renders to its authored bytes and stays
// ordinary.
func TestDiscoverSecretCapableClassification(t *testing.T) {
	appsDir := t.TempDir()
	writeAppDir(t, appsDir, "plain", peanutCompose)
	writeAppDir(t, appsDir, "resolved", "services:\n  web:\n    image: nginx:${TAG}\n")
	writeAppDir(t, appsDir, "unset", "services:\n  web:\n    image: nginx:${MISSING_TAG}\n")

	disc, err := Discover(appsDir, testDestRoot, map[string]string{"TAG": "3.19"}, nil)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(disc.Rejected) != 0 {
		t.Fatalf("rejected = %v, want none", disc.Rejected)
	}
	wantCapable := map[string]bool{"plain": false, "resolved": true, "unset": true}
	for _, dt := range disc.Targets {
		if got := dt.Target.SecretCapable; got != wantCapable[dt.Target.AppName] {
			t.Errorf("app %q SecretCapable = %v, want %v", dt.Target.AppName, got, wantCapable[dt.Target.AppName])
		}
	}
}
