package interp

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// renderOne is the common case: one document, one env, no reserved names.
func renderOne(t *testing.T, doc string, env map[string]string) Result {
	t.Helper()
	res, err := Render([]byte(doc), env, nil)
	if err != nil {
		t.Fatalf("Render(%q): %v", doc, err)
	}
	return res
}

// renderErr asserts Render fails and returns the error message.
func renderErr(t *testing.T, doc string, env map[string]string, reserved map[string]bool) string {
	t.Helper()
	_, err := Render([]byte(doc), env, reserved)
	if err == nil {
		t.Fatalf("Render(%q) succeeded, want an error", doc)
	}
	return err.Error()
}

func TestRenderNoDollarDocIsByteIdentical(t *testing.T) {
	doc := "services:\n  web:\n    image: nginx:alpine # no variables here\n"
	res := renderOne(t, doc, map[string]string{"TAG": "3.19"})
	if string(res.Rendered) != doc {
		t.Errorf("Rendered = %q, want byte-identical %q", res.Rendered, doc)
	}
	if len(res.Referenced) != 0 || len(res.Warnings) != 0 {
		t.Errorf("refs = %v, warnings = %v, want none", res.Referenced, res.Warnings)
	}
}

func TestRenderPlainReferences(t *testing.T) {
	env := map[string]string{"TAG": "3.19", "EMPTY": ""}
	cases := []struct {
		doc  string
		want string
	}{
		{"image: nginx:${TAG}\n", "image: nginx:3.19\n"},
		{"image: nginx:$TAG\n", "image: nginx:3.19\n"},
		{"a: ${TAG}${TAG}\n", "a: 3.193.19\n"},
		{"v: ${UNSET:-a b c}\n", "v: a b c\n"},
		{"v: ${A:-x}y}\n", "v: xy}\n"},
	}
	for _, tc := range cases {
		if got := string(renderOne(t, tc.doc, env).Rendered); got != tc.want {
			t.Errorf("Render(%q) = %q, want %q", tc.doc, got, tc.want)
		}
	}
}

// TestRenderEmptyResolutionIsPresentEmpty covers F2: an empty resolution must
// render as "" (a present-but-empty YAML string), never as a null, so the
// container sees the variable the way Compose reports it.
func TestRenderEmptyResolutionIsPresentEmpty(t *testing.T) {
	env := map[string]string{"EMPTY": ""}
	for _, doc := range []string{"v: ${EMPTY}\n", "v: $EMPTY\n"} {
		got := string(renderOne(t, doc, env).Rendered)
		if got != "v: \"\"\n" {
			t.Errorf("Render(%q) = %q, want the present-but-empty form %q", doc, got, "v: \"\"\n")
		}
	}
}

// TestRenderUnsetBareWarnsAndBlanks covers AR-2: a plain reference with no
// value blanks (Compose parity) and emits an explicit safe diagnostic naming
// only the variable.
func TestRenderUnsetBareWarnsAndBlanks(t *testing.T) {
	res := renderOne(t, "v: ${UNSET}\n", nil)
	if got := string(res.Rendered); got != "v: \"\"\n" {
		t.Errorf("Rendered = %q, want %q", got, "v: \"\"\n")
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "UNSET") {
		t.Errorf("warnings = %v, want one naming UNSET", res.Warnings)
	}
	if strings.Contains(res.Warnings[0], "variable") && !strings.Contains(res.Warnings[0], "is not set") {
		t.Errorf("warning = %q, want the not-set diagnostic", res.Warnings[0])
	}
	// A bare reference inside a word warns too, matching the engine.
	res = renderOne(t, "v: $UNSET$TAG\n", map[string]string{"TAG": "3.19"})
	if got := string(res.Rendered); got != "v: \"3.19\"\n" {
		t.Errorf("Rendered = %q, want %q", got, "v: \"3.19\"\n")
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "UNSET") {
		t.Errorf("warnings = %v, want one naming UNSET", res.Warnings)
	}
	// Warnings are deduplicated in first-occurrence order.
	res = renderOne(t, "a: ${UNSET}\nb: ${UNSET}\n", nil)
	if len(res.Warnings) != 1 {
		t.Errorf("warnings = %v, want the unset warning deduplicated to one", res.Warnings)
	}
}

func TestRenderOperatorForms(t *testing.T) {
	env := map[string]string{"SET": "real", "EMPTY": ""}
	cases := []struct {
		name  string
		doc   string
		want  string
		warns int
	}{
		{"default unset", "v: ${UNSET:-d}\n", "v: d\n", 0},
		{"default set", "v: ${SET:-d}\n", "v: real\n", 0},
		{"default empty uses", "v: ${EMPTY:-d}\n", "v: d\n", 0},
		{"dash default empty is set", "v: ${EMPTY-d}\n", "v: \"\"\n", 0},
		{"dash default unset", "v: ${UNSET-d}\n", "v: d\n", 0},
		{"plus set", "v: ${SET:+w}\n", "v: w\n", 0},
		{"plus empty", "v: ${EMPTY:+w}\n", "v: \"\"\n", 0},
		{"plus unset", "v: ${UNSET:+w}\n", "v: \"\"\n", 0},
		{"plus no colon empty is set", "v: ${EMPTY+w}\n", "v: w\n", 0},
		{"plus no colon unset", "v: ${UNSET+w}\n", "v: \"\"\n", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := renderOne(t, tc.doc, env)
			if got := string(res.Rendered); got != tc.want {
				t.Errorf("Render(%q) = %q, want %q", tc.doc, got, tc.want)
			}
			// Operator forms are not bare paths, so they never warn even when
			// the referenced name is unset; only the scan's bare-path rule does.
			if len(res.Warnings) != tc.warns {
				t.Errorf("warnings = %v, want %d", res.Warnings, tc.warns)
			}
		})
	}
}

func TestRenderRequiredOperators(t *testing.T) {
	env := map[string]string{"SET": "real", "EMPTY": ""}
	if res := renderOne(t, "v: ${SET:?must}\n", env); string(res.Rendered) != "v: real\n" {
		t.Errorf("required set = %q, want the value", res.Rendered)
	}
	// The no-colon form only fails on unset, so an empty value passes through.
	if res := renderOne(t, "v: ${EMPTY?must}\n", env); string(res.Rendered) != "v: \"\"\n" {
		t.Errorf("required no-colon empty = %q, want %q", res.Rendered, "v: \"\"\n")
	}
	errCases := []struct {
		name string
		doc  string
		want []string
	}{
		{"unset required with message", "v: ${UNSET:?provide it}\n", []string{"UNSET", "provide it"}},
		{"unset required bare", "v: ${UNSET:?}\n", []string{"UNSET"}},
		{"empty required colon", "v: ${EMPTY:?need a value}\n", []string{"EMPTY", "need a value"}},
		{"unset required no colon", "v: ${UNSET?need a value}\n", []string{"UNSET", "need a value"}},
	}
	for _, tc := range errCases {
		t.Run(tc.name, func(t *testing.T) {
			msg := renderErr(t, tc.doc, env, nil)
			for _, want := range tc.want {
				if !strings.Contains(msg, want) {
					t.Errorf("error = %q, want it to mention %q", msg, want)
				}
			}
			if !strings.Contains(msg, "line 1") {
				t.Errorf("error = %q, want a line number", msg)
			}
		})
	}
}

// TestRenderRequiredReasonIsRawNotResolved verifies a required-variable error
// carries the raw authored reason word, never its resolved form, and never
// document bytes beyond the variable name.
func TestRenderRequiredReasonIsRawNotResolved(t *testing.T) {
	env := map[string]string{"OTHER": "resolved-secret"} // UNSET stays unset so :? fires
	msg := renderErr(t, "v: ${UNSET:?${OTHER}}\n", env, nil)
	if !strings.Contains(msg, "${OTHER}") {
		t.Errorf("error = %q, want the raw authored reason word", msg)
	}
	if strings.Contains(msg, "resolved-secret") {
		t.Errorf("error = %q, want no resolved value in the message", msg)
	}
}

// TestRenderNestedWordsResolveRecursively covers AR-1 and F4: a reference
// inside a default, alternative, or required word resolves recursively exactly
// as the engine does, and every name inside the word is recorded.
func TestRenderNestedWordsResolveRecursively(t *testing.T) {
	env := map[string]string{"TAG": "3.19", "OTHER": "o", "SET": "real"}
	res := renderOne(t, "v: ${UNSET:-x$TAG}\n", env)
	if got := string(res.Rendered); got != "v: x3.19\n" {
		t.Errorf("Rendered = %q, want %q", got, "v: x3.19\n")
	}
	if got := strings.Join(res.Referenced, ","); got != "TAG,UNSET" {
		t.Errorf("Referenced = %q, want the word name recorded too", got)
	}
	res = renderOne(t, "v: ${UNSET:-${OTHER}}\n", env)
	if got := string(res.Rendered); got != "v: o\n" {
		t.Errorf("Rendered = %q, want %q", got, "v: o\n")
	}
	if got := strings.Join(res.Referenced, ","); got != "OTHER,UNSET" {
		t.Errorf("Referenced = %q, want the nested name recorded", got)
	}
	// A set variable short-circuits the word's value, but the engine still
	// interpolates and warns on the word, which the scan mirrors.
	res = renderOne(t, "v: ${SET:-x$UNSET}\n", env)
	if got := string(res.Rendered); got != "v: real\n" {
		t.Errorf("Rendered = %q, want %q", got, "v: real\n")
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "UNSET") {
		t.Errorf("warnings = %v, want the engine-matching word warning", res.Warnings)
	}
}

// TestRenderInvalidExpressionsFailClosed covers F3: expressions the engine
// rejects fail closed with a sanitized message that never quotes document text.
func TestRenderInvalidExpressionsFailClosed(t *testing.T) {
	docs := []string{
		"v: ${1TAG}\n",
		"v: ${}\n",
		"v: ${UNSET:=d}\n",
		"v: ${UNSET.d}\n",
		"v: ${UNSET:}\n",
		"v: ${A\n",
		"v: ${UNSET:-d\n",
	}
	for _, doc := range docs {
		msg := renderErr(t, doc, map[string]string{"OTHER": "o"}, nil)
		if !strings.Contains(msg, "line 1") || !strings.Contains(msg, "invalid variable expression") {
			t.Errorf("error = %q, want a sanitized invalid-expression error with a line", msg)
		}
		// The engine's InvalidTemplateError carries the matched document text;
		// it must never be echoed.
		if strings.Contains(msg, "${") || strings.Contains(msg, "UNSET") || strings.Contains(msg, "1TAG") {
			t.Errorf("error = %q, want no document text echoed", msg)
		}
	}
}

func TestRenderInvalidDollarPreserved(t *testing.T) {
	doc := "a: 100$ \nb: $\nc: $-d\nd: $.\n"
	res := renderOne(t, doc, nil)
	if got := string(res.Rendered); got != "a: 100$$ \nb: $$\nc: $$-d\nd: $$.\n" {
		t.Errorf("Rendered = %q, want invalid dollars preserved and escaped", got)
	}
	if len(res.Warnings) != 0 {
		t.Errorf("warnings = %v, want none for invalid expressions", res.Warnings)
	}
}

// TestRenderSinglePassValuesStayLiteral verifies a resolved value is inserted
// literally and then escaped, so the target re-parse never sees a new reference.
func TestRenderSinglePassValuesStayLiteral(t *testing.T) {
	env := map[string]string{
		"TRAP":   "${OTHER}",
		"DOLLAR": "p@ss$word",
		"BARE":   "$DOLLAR",
		"OTHER":  "should not resolve",
	}
	res := renderOne(t, "v: ${TRAP}\n", env)
	if want := "v: $${OTHER}\n"; string(res.Rendered) != want {
		t.Errorf("Rendered = %q, want %q", res.Rendered, want)
	}
	res = renderOne(t, "v: ${BARE}\n", env)
	if want := "v: $$DOLLAR\n"; string(res.Rendered) != want {
		t.Errorf("Rendered = %q, want %q", res.Rendered, want)
	}
	// A literal $$ in the document resolves to one dollar, then escapes back to
	// $$ so the target re-parse recovers the single dollar.
	res = renderOne(t, "v: a$$b\n", env)
	if want := "v: a$$b\n"; string(res.Rendered) != want {
		t.Errorf("Rendered = %q, want %q", res.Rendered, want)
	}
}

// TestRenderPlainRewriteWhenUnsafe covers F1: a resolved value that would not
// round-trip as a plain YAML string is rewritten double-quoted so the target's
// re-parse is exact instead of silently corrupting or mistyping.
func TestRenderPlainRewriteWhenUnsafe(t *testing.T) {
	cases := []struct {
		val  string
		want string
	}{
		{"null", "v: \"null\"\n"},
		{"true", "v: \"true\"\n"},
		{"100", "v: \"100\"\n"},
		{"0x10", "v: \"0x10\"\n"},
		{"3.19", "v: \"3.19\"\n"},
		{"yes", "v: \"yes\"\n"},
		{"a: b", "v: \"a: b\"\n"},
		{"#x", "v: \"#x\"\n"},
		{" x", "v: \" x\"\n"},
		{"x ", "v: \"x \"\n"},
		{"&anc", "v: \"&anc\"\n"},
		{"x\ny", "v: \"x\\ny\"\n"},
		// Safe plain values stay plain.
		{"a b:c\"d", "v: a b:c\"d\n"},
		{"p@ss$w0rd", "v: p@ss$$w0rd\n"},
		{"nginx:3.19", "v: nginx:3.19\n"},
	}
	for _, tc := range cases {
		got := string(renderOne(t, "v: ${VAL}\n", map[string]string{"VAL": tc.val}).Rendered)
		if got != tc.want {
			t.Errorf("Render(VAL=%q) = %q, want %q", tc.val, got, tc.want)
		}
	}
}

// TestRenderQuotedScalarsCanonical verifies quoted scalars are re-encoded
// canonically in their own style, preserving the author's quoting choice.
func TestRenderQuotedScalarsCanonical(t *testing.T) {
	env := map[string]string{"PASS": "p@ss$w0rd", "A": "1"}
	cases := []struct {
		doc  string
		want string
	}{
		{"token: \"${PASS}\"\n", "token: \"p@ss$$w0rd\"\n"},
		{"token: '${PASS}'\n", "token: 'p@ss$$w0rd'\n"},
		{"v: \"a\\\\b ${A}\"\n", "v: \"a\\\\b 1\"\n"},
		{"v: 'it''s ${A}'\n", "v: 'it''s 1'\n"},
		{"v: \"dq ${PASS}\"\n", "v: \"dq p@ss$$w0rd\"\n"},
	}
	for _, tc := range cases {
		if got := string(renderOne(t, tc.doc, env).Rendered); got != tc.want {
			t.Errorf("Render(%q) = %q, want %q", tc.doc, got, tc.want)
		}
	}
}

// TestRenderFailClosedContexts verifies references in value syntax the
// boundary does not re-serialize are rejected before any bytes are produced.
func TestRenderFailClosedContexts(t *testing.T) {
	env := map[string]string{"A": "1"}
	cases := []struct {
		doc  string
		want string
	}{
		{"v: |\n  ${A}\n", "block scalar references are not supported"},
		{"v: >-\n  ${A}\n", "block scalar references are not supported"},
		{"v: !!str ${A}\n", "tagged scalar references are not supported"},
		{"v: multi\n  line ${A}\n", "multi-line plain scalar references are not supported"},
	}
	for _, tc := range cases {
		msg := renderErr(t, tc.doc, env, nil)
		if !strings.Contains(msg, tc.want) {
			t.Errorf("error = %q, want it to mention %q", msg, tc.want)
		}
	}
	// The same shapes without a reference are preserved verbatim.
	for _, doc := range []string{"v: |\n  plain\n", "v: >-\n  folded\n", "v: !!str tagged\n", "v: multi\n  line\n"} {
		if got := string(renderOne(t, doc, env).Rendered); got != doc {
			t.Errorf("Render(%q) = %q, want byte-identical (no reference)", doc, got)
		}
	}
	// Invalid YAML fails closed before any bytes are produced.
	msg := renderErr(t, "v: [unclosed\n", env, nil)
	if !strings.Contains(msg, "not valid YAML") {
		t.Errorf("error = %q, want the invalid-YAML refusal", msg)
	}
}

// TestRenderKeysCommentsAliasesUntouched verifies the parse-before-interpolate
// boundary: only string values are interpolated, never keys, comments, or aliases.
func TestRenderKeysCommentsAliasesUntouched(t *testing.T) {
	env := map[string]string{"A": "1"}
	// A reference in a key is never interpolated.
	doc := "${A}: v\n"
	if got := string(renderOne(t, doc, env).Rendered); got != doc {
		t.Errorf("Render(%q) = %q, want the key untouched", doc, got)
	}
	if res := renderOne(t, doc, env); len(res.Referenced) != 0 {
		t.Errorf("Referenced = %v, want no reference from a key", res.Referenced)
	}
	// A reference in a comment is never interpolated.
	doc = "# ${A}\nv: b\n"
	if got := string(renderOne(t, doc, env).Rendered); got != doc {
		t.Errorf("Render(%q) = %q, want the comment untouched", doc, got)
	}
	// Anchors are preserved; the anchored value is rendered once.
	res := renderOne(t, "v: &anc ${A}\n", env)
	if got := string(res.Rendered); got != "v: &anc \"1\"\n" {
		t.Errorf("Rendered = %q, want the anchor preserved", got)
	}
	res = renderOne(t, "v: &anc \"dq ${A}\"\n", env)
	if got := string(res.Rendered); got != "v: &anc \"dq 1\"\n" {
		t.Errorf("Rendered = %q, want the anchored quoted value rendered", got)
	}
	// An alias node is never interpolated; it keeps referencing its anchor.
	doc = "a: &anc v\nb: *anc\n"
	if got := string(renderOne(t, doc, env).Rendered); got != doc {
		t.Errorf("Render(%q) = %q, want the alias untouched", doc, got)
	}
}

func TestRenderReservedReferences(t *testing.T) {
	reserved := map[string]bool{"TRUENAS_API_KEY": true}
	env := map[string]string{"TRUENAS_API_KEY": "secret-value", "OK": "fine", "OTHER": "o"}
	docs := []string{
		"a: ${TRUENAS_API_KEY}\n",
		"a: $TRUENAS_API_KEY\n",
		"a: ${TRUENAS_API_KEY:-x}\n",
		"a: ${OTHER:+x$TRUENAS_API_KEY}\n",
		"a: ${TRUENAS_API_KEY:?${OK}}\n",
		// A reserved name inside an unbalanced-brace word is still caught.
		"a: ${OK:-{x$TRUENAS_API_KEY}}\n",
	}
	for _, doc := range docs {
		msg := renderErr(t, doc, env, reserved)
		if !strings.Contains(msg, "reserved") || !strings.Contains(msg, "TRUENAS_API_KEY") {
			t.Errorf("error = %q, want it to name the reserved variable", msg)
		}
		if strings.Contains(msg, "secret-value") {
			t.Errorf("error = %q, want no resolved value in the message", msg)
		}
	}
	// The same name is an ordinary variable when not reserved.
	if res := renderOne(t, "a: ${TRUENAS_API_KEY}\n", env); !strings.Contains(string(res.Rendered), "secret-value") {
		t.Errorf("Rendered = %q, want the ordinary variable to resolve", res.Rendered)
	}
}

// TestRenderUnbalancedBraceRecovery verifies the scan over-records references
// in expressions whose braces are unbalanced, so reserved detection and
// redaction stay complete even when the engine's greedy match resolves them.
func TestRenderUnbalancedBraceRecovery(t *testing.T) {
	res := renderOne(t, "v: ${A:-{}}\n", nil)
	if got := strings.Join(res.Referenced, ","); got != "A" {
		t.Errorf("Referenced = %q, want the leading name recovered", got)
	}
	res = renderOne(t, "v: ${A:-$X{}}\n", map[string]string{"A": "set"})
	if got := strings.Join(res.Referenced, ","); got != "A,X" {
		t.Errorf("Referenced = %q, want the word name recovered too", got)
	}
	// A reserved reference behind an unbalanced expression is still a hard error.
	msg := renderErr(t, "v: ${A:-{}} $TRUENAS_API_KEY\n", map[string]string{"TRUENAS_API_KEY": "secret-value"}, map[string]bool{"TRUENAS_API_KEY": true})
	if !strings.Contains(msg, "reserved") {
		t.Errorf("error = %q, want a reserved error for the trailing reference", msg)
	}
}

func TestRenderFlowContexts(t *testing.T) {
	env := map[string]string{"A": "3.19", "PASS": "p@ss$w0rd"}
	cases := []struct {
		doc  string
		want string
	}{
		{"env: [$A, b]\n", "env: [\"3.19\", b]\n"},
		{"env: [\"E1=${PASS}\"]\n", "env: [\"E1=p@ss$$w0rd\"]\n"},
		{"x: {a: $A}\n", "x: {a: \"3.19\"}\n"},
	}
	for _, tc := range cases {
		if got := string(renderOne(t, tc.doc, env).Rendered); got != tc.want {
			t.Errorf("Render(%q) = %q, want %q", tc.doc, got, tc.want)
		}
	}
}

func TestRenderCRLFAndUnicode(t *testing.T) {
	env := map[string]string{"A": "1"}
	// A CRLF terminator is preserved; the value is rendered and re-parsed.
	got := string(renderOne(t, "v: ${A}\r\n", env).Rendered)
	if got != "v: \"1\"\r\n" {
		t.Errorf("Rendered = %q, want %q", got, "v: \"1\"\r\n")
	}
	// A multi-byte key shifts byte columns; the rune-column mapping locates it.
	got = string(renderOne(t, "kéy: ${A}\n", env).Rendered)
	if got != "kéy: \"1\"\n" {
		t.Errorf("Rendered = %q, want %q", got, "kéy: \"1\"\n")
	}
}

func TestRenderLineNumbers(t *testing.T) {
	_, err := Render([]byte("services:\n  web:\n    image: ${UNSET:?need}\n"), nil, nil)
	if err == nil {
		t.Fatal("Render succeeded, want a required-variable error")
	}
	if !strings.Contains(err.Error(), "line 3") {
		t.Errorf("error = %q, want line 3", err.Error())
	}
}

func TestRenderReferencedSortedDeduped(t *testing.T) {
	env := map[string]string{"A": "1", "B": "2"}
	res := renderOne(t, "x: ${A}\ny: $B\nz: ${C:-d}\nw: ${A}\n", env)
	want := "A,B,C"
	if got := strings.Join(res.Referenced, ","); got != want {
		t.Errorf("Referenced = %q, want sorted deduplicated %q", got, want)
	}
}

func TestRenderDeterminism(t *testing.T) {
	env := map[string]string{"A": "1", "B": "2"}
	doc := "x: ${A}${B}\ny: $A\nz: ${MISSING:-d}\n"
	first := renderOne(t, doc, env)
	second := renderOne(t, doc, env)
	if string(first.Rendered) != string(second.Rendered) {
		t.Errorf("renders differ: %q vs %q", first.Rendered, second.Rendered)
	}
	if strings.Join(first.Referenced, ",") != strings.Join(second.Referenced, ",") {
		t.Errorf("Referenced differs between identical renders")
	}
	if strings.Join(first.Warnings, "|") != strings.Join(second.Warnings, "|") {
		t.Errorf("Warnings differ between identical renders")
	}
}

func TestRenderNilInputs(t *testing.T) {
	res, err := Render([]byte("v: ${A}\n"), nil, nil)
	if err != nil {
		t.Fatalf("Render with nil env: %v", err)
	}
	if string(res.Rendered) != "v: \"\"\n" {
		t.Errorf("Rendered = %q, want the present-but-empty form", res.Rendered)
	}
	if len(res.Warnings) != 1 {
		t.Errorf("warnings = %v, want one unset warning", res.Warnings)
	}
}

func TestFromEnv(t *testing.T) {
	env := FromEnv([]string{"A=1", "B=", "C=a=b", "NOEQ", "=x"})
	if len(env) != 3 {
		t.Fatalf("env = %v, want exactly A, B, C", env)
	}
	if env["A"] != "1" || env["B"] != "" || env["C"] != "a=b" {
		t.Errorf("env = %v, want A=1, B empty, C=a=b", env)
	}
	if _, ok := env["NOEQ"]; ok {
		t.Error("entries without = must be skipped")
	}
	if len(FromEnv(nil)) != 0 {
		t.Error("FromEnv(nil) must return an empty map")
	}
}

func TestEscapeDollars(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", ""},
		{"plain", "plain"},
		{"a$b", "a$$b"},
		{"$", "$$"},
		{"$$", "$$$$"},
		{"p@ss$w0rd$x", "p@ss$$w0rd$$x"},
	}
	for _, tc := range cases {
		if got := EscapeDollars(tc.in); got != tc.want {
			t.Errorf("EscapeDollars(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestRenderFlowCollectionShape covers the flow-context quoting guard: a
// resolved value carrying flow indicators stays exactly one list element with
// its exact bytes after the target re-parses the stored document, instead of
// splitting the value or changing the collection shape.
func TestRenderFlowCollectionShape(t *testing.T) {
	cases := []struct {
		doc  string
		env  map[string]string
		key  string
		want []string
	}{
		{"command: [echo, $ARGS]\n", map[string]string{"ARGS": "a,b"}, "command", []string{"echo", "a,b"}},
		{"env: [$A]\n", map[string]string{"A": "a: b"}, "env", []string{"a: b"}},
		{"env: [$A]\n", map[string]string{"A": "[x]"}, "env", []string{"[x]"}},
		{"env: [$A, b]\n", map[string]string{"A": "x,y"}, "env", []string{"x,y", "b"}},
	}
	for _, tc := range cases {
		res := renderOne(t, tc.doc, tc.env)
		var parsed map[string]any
		if err := yaml.Unmarshal(res.Rendered, &parsed); err != nil {
			t.Fatalf("Render(%q) = %q, re-parse failed: %v", tc.doc, res.Rendered, err)
		}
		seq, ok := parsed[tc.key].([]any)
		if !ok {
			t.Fatalf("Render(%q) = %q, want a flow sequence at %q", tc.doc, res.Rendered, tc.key)
		}
		if len(seq) != len(tc.want) {
			t.Fatalf("Render(%q) = %q, want %d elements, got %d", tc.doc, res.Rendered, len(tc.want), len(seq))
		}
		for i, want := range tc.want {
			got, ok := seq[i].(string)
			if !ok || got != want {
				t.Errorf("Render(%q) element %d = %v, want %q", tc.doc, i, seq[i], want)
			}
		}
	}
}

// TestRenderUnsafeScalarsEscapedNotRaw covers the line-separator and C1/DEL
// corruption class: a resolved value carrying those bytes is stored in its
// escaped form, never raw, so the target re-parse recovers the exact value
// instead of folding or dropping it. The rendered output stays pure ASCII
// because every unsafe byte has an escape form.
func TestRenderUnsafeScalarsEscapedNotRaw(t *testing.T) {
	cases := []struct {
		name string
		val  string
	}{
		{"NEL", "a\u0085b"},
		{"LS", "a\u2028b"},
		{"PS", "a\u2029b"},
		{"DEL", "a\x7fb"},
		{"C1", "a\u0080b\u009fc"},
	}
	for _, tc := range cases {
		for _, doc := range []string{"v: ${VAL}\n", "v: \"${VAL}\"\n"} {
			res := renderOne(t, doc, map[string]string{"VAL": tc.val})
			for _, b := range res.Rendered {
				if b >= 0x7f {
					t.Errorf("Render(%s) = %q, want no raw control or high bytes", tc.name, res.Rendered)
					break
				}
			}
			var parsed struct {
				V string `yaml:"v"`
			}
			if err := yaml.Unmarshal(res.Rendered, &parsed); err != nil {
				t.Fatalf("Render(%s) = %q, re-parse failed: %v", tc.name, res.Rendered, err)
			}
			if parsed.V != tc.val {
				t.Errorf("Render(%s) round-trips to %q, want %q", tc.name, parsed.V, tc.val)
			}
		}
	}
}

// TestRenderInvalidUTF8FailsClosed covers the unsupported scope boundary: bytes
// that are not valid UTF-8 have no YAML string representation, so the render
// refuses with a sanitized error naming only the line, and the value is never
// echoed.
func TestRenderInvalidUTF8FailsClosed(t *testing.T) {
	bad := "a\xffb"
	for _, doc := range []string{"v: ${VAL}\n", "v: \"${VAL}\"\n"} {
		msg := renderErr(t, doc, map[string]string{"VAL": bad}, nil)
		if !strings.Contains(msg, "line 1") {
			t.Errorf("Render(%q) error = %q, want the line named", doc, msg)
		}
		if strings.Contains(msg, bad) {
			t.Errorf("Render(%q) error = %q, want the invalid value not echoed", doc, msg)
		}
	}
}
