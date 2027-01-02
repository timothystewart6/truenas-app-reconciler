package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

// interpEnviron builds the process-environment source for interpolation from
// KEY=VALUE pairs. Synthetic values only.
func interpEnviron(pairs ...string) func() []string {
	return func() []string { return pairs }
}

// assertEscapeInvariant checks that every dollar sign in s is part of a $$
// pair, the deploy-stability invariant of the rendered form.
func assertEscapeInvariant(t *testing.T, s string) {
	t.Helper()
	for i := 0; i < len(s); i++ {
		if s[i] != '$' {
			continue
		}
		if i+1 >= len(s) || s[i+1] != '$' {
			t.Fatalf("rendered bytes %q have a lone $ at %d", s, i)
		}
		i++
	}
}

func TestRunInterpolatesSecretIntoDestinationFile(t *testing.T) {
	f := newFakeMiddleware(t)
	convergedApp(t, f)
	// The stored file still carries the authored form, so the run must
	// replace it with the rendered form.
	f.setFile(testDest, []byte("services:\n  web:\n    token: ${KOMETA_TOKEN}\n"))
	composePath := writeCompose(t, "services:\n  web:\n    token: ${KOMETA_TOKEN}\n")
	var stdout, stderr strings.Builder

	code := run(context.Background(), &stdout, &stderr, baseArgs(composePath), testEnv(f, "test-api-key"), interpEnviron("KOMETA_TOKEN=synthetic-token-value"))
	if code != exitOK {
		t.Fatalf("exit code = %d, want 0; stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "write-file "+testDest) {
		t.Errorf("stdout = %q, want the write-file action", stdout.String())
	}
	content, _ := f.getFile(testDest)
	if !strings.Contains(string(content), "token: synthetic-token-value") {
		t.Errorf("stored file = %q, want the resolved value", content)
	}
	if strings.Contains(string(content), "${KOMETA_TOKEN}") {
		t.Errorf("stored file = %q, want no unreferenced expression", content)
	}
}

func TestRunEscapesDollarInResolvedValue(t *testing.T) {
	f := newFakeMiddleware(t)
	convergedApp(t, f)
	f.setFile(testDest, []byte("services:\n  web:\n    token: ${PASS}\n"))
	composePath := writeCompose(t, "services:\n  web:\n    token: ${PASS}\n")

	code := run(context.Background(), &strings.Builder{}, &strings.Builder{}, baseArgs(composePath), testEnv(f, "test-api-key"), interpEnviron("PASS=p@ss$w0rd"))
	if code != exitOK {
		t.Fatalf("exit code = %d, want 0", code)
	}
	content, _ := f.getFile(testDest)
	// The resolved dollar is doubled so the TrueNAS-side re-parse recovers
	// the exact original value regardless of the target environment.
	if !strings.Contains(string(content), "token: p@ss$$w0rd") {
		t.Errorf("stored file = %q, want the escaped value", content)
	}
	assertEscapeInvariant(t, string(content))
}

func TestRunMissingRequiredVariableExitsUsageBeforeAPICall(t *testing.T) {
	f := newFakeMiddleware(t)
	convergedApp(t, f)
	composePath := writeCompose(t, "services:\n  web:\n    token: ${KOMETA_TOKEN:?provide it}\n")
	var stdout, stderr strings.Builder

	code := run(context.Background(), &stdout, &stderr, baseArgs(composePath), testEnv(f, "test-api-key"), nil)
	if code != exitUsage {
		t.Fatalf("exit code = %d, want 2; stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "KOMETA_TOKEN") {
		t.Errorf("stderr = %q, want the missing variable named", stderr.String())
	}
	if len(f.callLog()) != 0 {
		t.Errorf("API calls happened before the render failure: %v", f.callLog())
	}
}

func TestRunUnsetOptionalVariableWarnsAndBlanks(t *testing.T) {
	f := newFakeMiddleware(t)
	// The stored file already carries the rendered blank form and the apply
	// record matches it, so the run is a true no-op distinguished only by
	// the warning.
	rendered := []byte("services:\n  web:\n    image: \"nginx:\"\n")
	convergedApp(t, f)
	f.setFile(testDest, rendered)
	sum := sha256.Sum256(rendered)
	f.setFile(testDest+".reconciler-state", []byte(`{"revision":"`+hex.EncodeToString(sum[:])+`","pending":false}`))
	composePath := writeCompose(t, "services:\n  web:\n    image: \"nginx:${TAG}\"\n")
	var stdout, stderr strings.Builder

	code := run(context.Background(), &stdout, &stderr, baseArgs(composePath), testEnv(f, "test-api-key"), nil)
	if code != exitOK {
		t.Fatalf("exit code = %d, want 0; stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "warning") || !strings.Contains(stderr.String(), "TAG") {
		t.Errorf("stderr = %q, want an unset-variable warning naming TAG", stderr.String())
	}
	if !strings.Contains(stdout.String(), "converged") {
		t.Errorf("stdout = %q, want a converged report", stdout.String())
	}
	if len(f.callsFor("filesystem.put")) != 0 {
		t.Errorf("unexpected uploads for a converged warned run: %v", f.callLog())
	}
}

func TestRunReservedVariableExitsUsageBeforeAPICall(t *testing.T) {
	f := newFakeMiddleware(t)
	convergedApp(t, f)
	composePath := writeCompose(t, "services:\n  web:\n    key: ${TRUENAS_API_KEY}\n")
	var stdout, stderr strings.Builder

	code := run(context.Background(), &stdout, &stderr, baseArgs(composePath), testEnv(f, "test-api-key"), interpEnviron("TRUENAS_API_KEY=should-not-resolve"))
	if code != exitUsage {
		t.Fatalf("exit code = %d, want 2; stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "reserved") {
		t.Errorf("stderr = %q, want a reserved-variable report", stderr.String())
	}
	if len(f.callLog()) != 0 {
		t.Errorf("API calls happened before the render failure: %v", f.callLog())
	}
}

func TestRunRedactsReferencedValueFromErrors(t *testing.T) {
	f := newFakeMiddleware(t)
	convergedApp(t, f)
	f.setFile(testDest, []byte("services:\n  web:\n    token: ${KOMETA_TOKEN}\n"))
	composePath := writeCompose(t, "services:\n  web:\n    token: ${KOMETA_TOKEN}\n")
	// The upstream failure echoes the resolved value; the outcome line must
	// redact it exactly like a credential.
	f.setRedeployErr("middleware rejected the change: saw sup3r-synthetic in the environment")
	var stdout, stderr strings.Builder

	code := run(context.Background(), &stdout, &stderr, baseArgs(composePath), testEnv(f, "test-api-key"), interpEnviron("KOMETA_TOKEN=sup3r-synthetic"))
	if code != exitFailed {
		t.Fatalf("exit code = %d, want 1; stderr: %s", code, stderr.String())
	}
	if strings.Contains(stderr.String(), "sup3r-synthetic") {
		t.Errorf("stderr = %q, want the resolved value redacted", stderr.String())
	}
	if !strings.Contains(stderr.String(), "[redacted]") {
		t.Errorf("stderr = %q, want a redaction marker", stderr.String())
	}
}

func TestRunInterpMigrationReappliesAuthoredStoredDoc(t *testing.T) {
	f := newFakeMiddleware(t)
	f.setApp(testApp, "RUNNING", map[string]any{
		"include":  []any{testDest},
		"services": map[string]any{},
	})
	// A pre-upgrade target stores the authored form and records its digest.
	authored := []byte("services:\n  web:\n    image: nginx:${TAG}\n")
	f.setFile(testDest, authored)
	sum := sha256.Sum256(authored)
	f.setFile(testDest+".reconciler-state", []byte(`{"revision":"`+hex.EncodeToString(sum[:])+`","pending":false}`))
	composePath := writeCompose(t, "services:\n  web:\n    image: nginx:${TAG}\n")
	var stdout, stderr strings.Builder

	code := run(context.Background(), &stdout, &stderr, baseArgs(composePath), testEnv(f, "test-api-key"), interpEnviron("TAG=3.19"))
	if code != exitOK {
		t.Fatalf("first run exit code = %d, want 0; stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "write-file "+testDest) {
		t.Errorf("stdout = %q, want the one-time migration write", stdout.String())
	}
	content, _ := f.getFile(testDest)
	if !strings.Contains(string(content), "image: nginx:3.19") {
		t.Errorf("stored file = %q, want the rendered form", content)
	}
	uploadsAfterMigration := len(f.callsFor("filesystem.put"))

	// The second run is a converged no-op: the rendered form is stable.
	stdout.Reset()
	stderr.Reset()
	code = run(context.Background(), &stdout, &stderr, baseArgs(composePath), testEnv(f, "test-api-key"), interpEnviron("TAG=3.19"))
	if code != exitOK {
		t.Fatalf("second run exit code = %d, want 0; stderr: %s", code, stderr.String())
	}
	if len(f.callsFor("filesystem.put")) != uploadsAfterMigration {
		t.Errorf("second run uploaded again: %v", f.callLog())
	}
}

func TestRunBatchSecretRotationTouchesOnlyOwningApp(t *testing.T) {
	f := newFakeMiddleware(t)
	appsDir := batchAppsDir(t, map[string]string{
		"kometa": "services:\n  kometa:\n    token: ${KOMETA_TOKEN}\n",
		"plex":   "services:\n  plex:\n    image: plexinc/pms-docker:1.43.6.11212-fa660d0cd\n",
	})
	first := interpEnviron("KOMETA_TOKEN=token-one")
	if code := run(context.Background(), &strings.Builder{}, &strings.Builder{}, batchArgs(appsDir), testEnv(f, "test-api-key"), first); code != exitOK {
		t.Fatalf("first run exit code = %d", code)
	}
	plexBytes, _ := f.getFile(batchDest("plex"))
	redeployAfterFirst := len(f.callsFor("app.redeploy"))

	// A rotation with Git unchanged is a new resolved value: the owning app
	// is re-written and redeployed, the sibling is untouched.
	rotated := interpEnviron("KOMETA_TOKEN=token-two")
	var stdout, stderr strings.Builder
	if code := run(context.Background(), &stdout, &stderr, batchArgs(appsDir), testEnv(f, "test-api-key"), rotated); code != exitOK {
		t.Fatalf("rotation run exit code = %d; stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), `applied: app "kometa"`) {
		t.Errorf("stdout = %q, want the kometa apply", stdout.String())
	}
	if strings.Contains(stdout.String(), `applied: app "plex"`) {
		t.Errorf("stdout = %q, want the sibling untouched", stdout.String())
	}
	if content, _ := f.getFile(batchDest("kometa")); !strings.Contains(string(content), "token: token-two") {
		t.Errorf("kometa file = %q, want the rotated value", content)
	}
	if after, _ := f.getFile(batchDest("plex")); string(after) != string(plexBytes) {
		t.Error("sibling compose file changed during a secret rotation")
	}

	// The durable apply record must never carry a secret value: the sidecar
	// holds only the rendered-bytes digest and the pending flag, so a rotation
	// leaves no secret in persistent state.
	state, ok := f.getFile(batchDest("kometa") + ".reconciler-state")
	if !ok {
		t.Fatalf("kometa apply record missing after the rotation run")
	}
	if strings.Contains(string(state), "token-two") || strings.Contains(string(state), "token-one") {
		t.Errorf("apply record = %q, want no secret value in durable state", string(state))
	}
	if len(f.callsFor("app.redeploy")) != redeployAfterFirst+1 {
		t.Errorf("redeploy calls = %d, want exactly one more; log: %v", len(f.callsFor("app.redeploy")), f.callLog())
	}

	// A repeated run with the same resolved values is a zero-write no-op.
	uploadsBefore := len(f.callsFor("filesystem.put"))
	if code := run(context.Background(), &strings.Builder{}, &strings.Builder{}, batchArgs(appsDir), testEnv(f, "test-api-key"), rotated); code != exitOK {
		t.Fatalf("repeat run exit code = %d", code)
	}
	if len(f.callsFor("filesystem.put")) != uploadsBefore {
		t.Errorf("repeat run uploaded again: %v", f.callLog())
	}
}

func TestRunBatchMissingRequiredVariableRejectsOnlyThatApp(t *testing.T) {
	f := newFakeMiddleware(t)
	appsDir := batchAppsDir(t, map[string]string{
		"plex":   "services:\n  plex:\n    image: plexinc/pms-docker:1.43.6.11212-fa660d0cd\n",
		"kometa": "services:\n  kometa:\n    token: ${KOMETA_TOKEN:?provide it}\n",
	})
	var stdout, stderr strings.Builder
	code := run(context.Background(), &stdout, &stderr, batchArgs(appsDir), testEnv(f, "test-api-key"), nil)
	if code != exitFailed {
		t.Errorf("exit code = %d, want 1 for the rejected app; stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "kometa") || !strings.Contains(stderr.String(), "KOMETA_TOKEN") {
		t.Errorf("stderr = %q, want the rejected app and variable reported", stderr.String())
	}
	if len(f.callsFor("app.create")) != 1 {
		t.Errorf("app.create calls = %d, want 1 (only plex); log: %v", len(f.callsFor("app.create")), f.callLog())
	}
	if _, ok := f.getFile(batchDest("kometa")); ok {
		t.Error("rejected app got a destination file; its last good file must stay untouched")
	}
}

// TestReferencedValuesIncludesEscapedForm covers AR-5/S1 at the unit level:
// a referenced value that carries a dollar sign contributes both its raw and
// its dollar-escaped form to the redaction set, because the rendered document
// stores the escaped form and an upstream error can echo either one.
func TestReferencedValuesIncludesEscapedForm(t *testing.T) {
	env := map[string]string{
		"PASS":  "p@ss$w0rd",
		"PLAIN": "noplaceholder",
		"EMPTY": "",
	}
	got := referencedValues(env, []string{"PASS", "PLAIN", "EMPTY", "MISSING"})
	hasRaw, hasEscaped, plainCount := false, false, 0
	for _, v := range got {
		switch {
		case v == "p@ss$w0rd":
			hasRaw = true
		case v == "p@ss$$w0rd":
			hasEscaped = true
		case v == "noplaceholder":
			plainCount++
		}
		if v == "" {
			t.Errorf("referencedValues = %v, want no empty values", got)
		}
	}
	if !hasRaw || !hasEscaped {
		t.Errorf("referencedValues = %v, want both raw and escaped forms of the dollar value", got)
	}
	if plainCount != 1 {
		t.Errorf("referencedValues = %v, want the dollar-free value exactly once", got)
	}
}

// TestRunRedactsEscapedFormOfDollarValue covers AR-5/S1 end to end: an
// upstream failure that echoes the dollar-escaped form the rendered document
// actually stores is still redacted, which a raw-only redaction set would miss.
func TestRunRedactsEscapedFormOfDollarValue(t *testing.T) {
	f := newFakeMiddleware(t)
	convergedApp(t, f)
	f.setFile(testDest, []byte("services:\n  web:\n    token: ${PASS}\n"))
	composePath := writeCompose(t, "services:\n  web:\n    token: ${PASS}\n")
	f.setRedeployErr("middleware rejected the change: saw p@ss$$w0rd in the environment")
	var stdout, stderr strings.Builder

	code := run(context.Background(), &stdout, &stderr, baseArgs(composePath), testEnv(f, "test-api-key"), interpEnviron("PASS=p@ss$w0rd"))
	if code != exitFailed {
		t.Fatalf("exit code = %d, want 1; stderr: %s", code, stderr.String())
	}
	if strings.Contains(stderr.String(), "p@ss$$w0rd") || strings.Contains(stderr.String(), "p@ss$w0rd") {
		t.Errorf("stderr = %q, want the resolved value redacted in both forms", stderr.String())
	}
	if !strings.Contains(stderr.String(), "[redacted]") {
		t.Errorf("stderr = %q, want a redaction marker", stderr.String())
	}
}

// TestRunInvalidYAMLExitsUsageBeforeAPICall verifies the render boundary fails
// closed on a document that is not valid YAML: a usage error before any
// TrueNAS call, with no document bytes or resolved values echoed.
func TestRunInvalidYAMLExitsUsageBeforeAPICall(t *testing.T) {
	f := newFakeMiddleware(t)
	convergedApp(t, f)
	composePath := writeCompose(t, "services:\n  web:\n    image: nginx:LEAKME\n  bad: [oops\n")
	var stdout, stderr strings.Builder

	code := run(context.Background(), &stdout, &stderr, baseArgs(composePath), testEnv(f, "test-api-key"), interpEnviron("TAG=3.19"))
	if code != exitUsage {
		t.Fatalf("exit code = %d, want 2; stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "not valid YAML") {
		t.Errorf("stderr = %q, want the invalid-YAML refusal", stderr.String())
	}
	if len(f.callLog()) != 0 {
		t.Errorf("API calls happened before the render failure: %v", f.callLog())
	}
	if strings.Contains(stderr.String(), "LEAKME") || strings.Contains(stderr.String(), "nginx") {
		t.Errorf("stderr = %q, want no document content echoed", stderr.String())
	}
}
