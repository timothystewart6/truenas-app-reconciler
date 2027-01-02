package interp

import (
	"strings"
	"testing"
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
		{"v: ${EMPTY}\n", "v: \n"},
		{"v: $EMPTY\n", "v: \n"},
		{"a: ${TAG}${TAG}\n", "a: 3.193.19\n"},
	}
	for _, tc := range cases {
		if got := string(renderOne(t, tc.doc, env).Rendered); got != tc.want {
			t.Errorf("Render(%q) = %q, want %q", tc.doc, got, tc.want)
		}
	}
}

func TestRenderOperatorForms(t *testing.T) {
	env := map[string]string{"SET": "real", "EMPTY": ""}
	cases := []struct {
		name string
		doc  string
		want string
	}{
		{"default unset", "v: ${UNSET:-d}\n", "v: d\n"},
		{"default set", "v: ${SET:-d}\n", "v: real\n"},
		{"default empty uses", "v: ${EMPTY:-d}\n", "v: d\n"},
		{"dash default empty is set", "v: ${EMPTY-d}\n", "v: \n"},
		{"dash default unset", "v: ${UNSET-d}\n", "v: d\n"},
		{"plus set", "v: ${SET:+w}\n", "v: w\n"},
		{"plus empty", "v: ${EMPTY:+w}\n", "v: \n"},
		{"plus unset", "v: ${UNSET:+w}\n", "v: \n"},
		{"plus no colon empty is set", "v: ${EMPTY+w}\n", "v: w\n"},
		{"plus no colon unset", "v: ${UNSET+w}\n", "v: \n"},
		{"word with spaces", "v: ${UNSET:-a b c}\n", "v: a b c\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := string(renderOne(t, tc.doc, env).Rendered); got != tc.want {
				t.Errorf("Render(%q) = %q, want %q", tc.doc, got, tc.want)
			}
		})
	}
}

func TestRenderRequiredOperators(t *testing.T) {
	env := map[string]string{"SET": "real", "EMPTY": ""}
	if res := renderOne(t, "v: ${SET:?must}\n", env); string(res.Rendered) != "v: real\n" {
		t.Errorf("required set = %q, want the value", res.Rendered)
	}
	if res := renderOne(t, "v: ${EMPTY?must}\n", env); string(res.Rendered) != "v: \n" {
		t.Errorf("required no-colon empty = %q, want the empty value", res.Rendered)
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
			_, err := Render([]byte(tc.doc), env, nil)
			if err == nil {
				t.Fatalf("Render(%q) succeeded, want a required-variable error", tc.doc)
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error = %q, want it to mention %q", err.Error(), want)
				}
			}
			if !strings.Contains(err.Error(), "line 1") {
				t.Errorf("error = %q, want a line number", err.Error())
			}
		})
	}
}

func TestRenderSinglePassValuesStayLiteral(t *testing.T) {
	env := map[string]string{
		"TRAP":   "${OTHER}",
		"DOLLAR": "p@ss$word",
		"BARE":   "$DOLLAR",
		"OTHER":  "should not resolve",
	}
	// A value containing ${OTHER} is inserted literally and then escaped, so
	// the deploy-time re-parse sees it as literal text, never a new reference.
	res := renderOne(t, "v: ${TRAP}\n", env)
	if want := "v: $${OTHER}\n"; string(res.Rendered) != want {
		t.Errorf("Rendered = %q, want %q", res.Rendered, want)
	}
	// A value containing a bare $DOLLAR reference is likewise never rescanned.
	res = renderOne(t, "v: ${BARE}\n", env)
	if want := "v: $$DOLLAR\n"; string(res.Rendered) != want {
		t.Errorf("Rendered = %q, want %q", res.Rendered, want)
	}
	// A literal $$ in the document resolves to one dollar, then escapes back
	// to $$ so the target re-parse recovers the single dollar.
	res = renderOne(t, "v: a$$b\n", env)
	if want := "v: a$$b\n"; string(res.Rendered) != want {
		t.Errorf("Rendered = %q, want %q", res.Rendered, want)
	}
}

func TestRenderEscapeInvariant(t *testing.T) {
	docs := []string{
		"v: ${DOLLAR} ${PLAIN} $$ ${UNSET:-x$y}\n",
		"a: $PLAIN\nb: ${UNSET}\nc: $$\n",
	}
	env := map[string]string{"PLAIN": "p", "DOLLAR": "p@ss$w0rd$"}
	for _, doc := range docs {
		res := renderOne(t, doc, env)
		rendered := string(res.Rendered)
		// Every $ in the rendered output must be part of a $$ pair.
		for i := 0; i < len(rendered); i++ {
			if rendered[i] != '$' {
				continue
			}
			if i+1 >= len(rendered) || rendered[i+1] != '$' {
				t.Fatalf("Rendered %q has a lone $ at %d", rendered, i)
			}
			i++
		}
	}
	// A resolved value with dollars must survive the deploy-time re-parse as
	// the exact original value.
	res := renderOne(t, "v: ${DOLLAR}\n", env)
	if want := "v: p@ss$$w0rd$$\n"; string(res.Rendered) != want {
		t.Errorf("Rendered = %q, want %q", res.Rendered, want)
	}
}

func TestRenderUnsetWarnings(t *testing.T) {
	res := renderOne(t, "a: ${MISSING}\nb: $MISSING\nc: ${MISSING:-d}\nd: ${OTHER-MISSING}\n", nil)
	if len(res.Warnings) != 1 {
		t.Fatalf("warnings = %v, want exactly one deduplicated warning", res.Warnings)
	}
	if !strings.Contains(res.Warnings[0], "MISSING") {
		t.Errorf("warning = %q, want it to name MISSING", res.Warnings[0])
	}
	if strings.Contains(res.Warnings[0], "-d") {
		t.Errorf("warning = %q, want only the variable name", res.Warnings[0])
	}
	// Set-but-empty is not a warning.
	res = renderOne(t, "v: ${EMPTY}\n", map[string]string{"EMPTY": ""})
	if len(res.Warnings) != 0 {
		t.Errorf("warnings = %v, want none for a set-but-empty variable", res.Warnings)
	}
}

func TestRenderReferencedCollection(t *testing.T) {
	env := map[string]string{"B": "2"}
	res := renderOne(t, "x: ${A}\ny: $B\nz: ${C:-d}\nw: ${A}\n", env)
	want := "A,B,C"
	if got := strings.Join(res.Referenced, ","); got != want {
		t.Errorf("Referenced = %q, want sorted deduplicated %q", got, want)
	}
}

func TestRenderReservedReferences(t *testing.T) {
	reserved := map[string]bool{"TRUENAS_API_KEY": true}
	env := map[string]string{"TRUENAS_API_KEY": "secret-value", "OK": "fine"}
	docs := []string{
		"a: ${TRUENAS_API_KEY}\n",
		"a: $TRUENAS_API_KEY\n",
		"a: ${TRUENAS_API_KEY:-x}\n",
	}
	for _, doc := range docs {
		_, err := Render([]byte(doc), env, reserved)
		if err == nil {
			t.Fatalf("Render(%q) succeeded, want a reserved-variable error", doc)
		}
		if !strings.Contains(err.Error(), "reserved") || !strings.Contains(err.Error(), "TRUENAS_API_KEY") {
			t.Errorf("error = %q, want it to name the reserved variable", err.Error())
		}
		if strings.Contains(err.Error(), "secret-value") {
			t.Errorf("error = %q, want no resolved value in the message", err.Error())
		}
	}
	// The same name is an ordinary variable when not reserved.
	if res := renderOne(t, "a: ${TRUENAS_API_KEY}\n", env); !strings.Contains(string(res.Rendered), "secret-value") {
		t.Errorf("Rendered = %q, want the ordinary variable to resolve", res.Rendered)
	}
}

func TestRenderMalformedErrors(t *testing.T) {
	cases := []struct {
		name string
		doc  string
		want string
	}{
		{"unterminated brace", "v: ${UNSET\n", "unterminated"},
		{"unsupported operator after colon", "v: ${UNSET:}\n", "unsupported operator"},
		{"unterminated word", "v: ${UNSET:-d\n", "unterminated"},
		{"empty name", "v: ${}\n", "empty name"},
		{"unsupported operator", "v: ${UNSET:=d}\n", "unsupported operator"},
		{"unsupported char after name", "v: ${UNSET.d}\n", "unsupported character"},
		{"nested expression in word", "v: ${UNSET:-${OTHER}}\n", "nested"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Render([]byte(tc.doc), map[string]string{"OTHER": "o"}, nil)
			if err == nil {
				t.Fatalf("Render(%q) succeeded, want an error mentioning %q", tc.doc, tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %q, want it to mention %q", err.Error(), tc.want)
			}
			if !strings.Contains(err.Error(), "line 1") {
				t.Errorf("error = %q, want a line number", err.Error())
			}
		})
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

func TestRenderLineNumbers(t *testing.T) {
	_, err := Render([]byte("services:\n  web:\n    image: ${UNSET:?need}\n"), nil, nil)
	if err == nil {
		t.Fatal("Render succeeded, want a required-variable error")
	}
	if !strings.Contains(err.Error(), "line 3") {
		t.Errorf("error = %q, want line 3", err.Error())
	}
}

func TestRenderSpecialCharactersAndUnicode(t *testing.T) {
	env := map[string]string{
		"VAL":  "a b:c\"d'é\ne",
		"UNIC": "pässwörd ✓",
	}
	res := renderOne(t, "v: ${VAL}\nu: ${UNIC}\n", env)
	if !strings.Contains(string(res.Rendered), "a b:c\"d'é\ne") {
		t.Errorf("Rendered = %q, want the embedded newline preserved", res.Rendered)
	}
	if !strings.Contains(string(res.Rendered), "pässwörd ✓") {
		t.Errorf("Rendered = %q, want the unicode value preserved", res.Rendered)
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
	if string(res.Rendered) != "v: \n" {
		t.Errorf("Rendered = %q, want the empty value", res.Rendered)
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
