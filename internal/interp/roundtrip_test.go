package interp

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/compose-spec/compose-go/v2/template"
	"gopkg.in/yaml.v3"
)

// nativePipeline models what the target's Compose does to a stored document:
// parse it as YAML, then interpolate every string value against the given
// environment, in that order. It returns each string scalar's resolved value
// keyed by a structural path, plus the scalar's YAML tag, so a test can assert
// both the resolved text and the stored type. Keys are never interpolated,
// matching Compose's parse-before-interpolate behavior.
func nativePipeline(t *testing.T, doc string, env map[string]string) (values, tags map[string]string) {
	t.Helper()
	var root yaml.Node
	if err := yaml.Unmarshal([]byte(doc), &root); err != nil {
		t.Fatalf("pipeline parse %q: %v", doc, err)
	}
	values = map[string]string{}
	tags = map[string]string{}
	var walk func(n *yaml.Node, path string)
	walk = func(n *yaml.Node, path string) {
		switch n.Kind {
		case yaml.MappingNode:
			for i := 0; i+1 < len(n.Content); i += 2 {
				walk(n.Content[i+1], path+"."+n.Content[i].Value)
			}
		case yaml.SequenceNode:
			for i, item := range n.Content {
				walk(item, fmt.Sprintf("%s[%d]", path, i))
			}
		case yaml.ScalarNode:
			resolved, err := template.Substitute(n.Value, func(name string) (string, bool) {
				v, ok := env[name]
				return v, ok
			})
			if err != nil {
				t.Fatalf("pipeline interpolate %s = %q: %v", path, n.Value, err)
			}
			values[path] = resolved
			tags[path] = n.Tag
		}
	}
	if root.Kind == yaml.DocumentNode && len(root.Content) > 0 {
		walk(root.Content[0], "$")
	}
	return values, tags
}

// roundTripCorpus is a set of documents Render accepts, spanning plain,
// quoted, empty, nested, unsafe-plain, escaped-dollar, anchor, flow, CRLF, and
// unicode-key forms. For each, the rendered bytes must re-enter the target
// pipeline and resolve to exactly the authored document's resolved values.
var roundTripCorpus = []struct {
	doc string
	env map[string]string
}{
	{"image: nginx:${TAG}\n", map[string]string{"TAG": "3.19"}},
	{"services:\n  web:\n    image: nginx:${TAG}\n    # ${TAG}\n", map[string]string{"TAG": "3.19"}},
	{"v: ${EMPTY}\n", map[string]string{"EMPTY": ""}},
	{"v: $EMPTY\n", map[string]string{"EMPTY": ""}},
	{"v: ${UNSET:-d}\nw: ${UNSET:+w}\n", nil},
	{"v: ${PASS}\n", map[string]string{"PASS": "p@ss$w0rd"}},
	{"token: \"${PASS}\"\n", map[string]string{"PASS": "p@ss$w0rd"}},
	{"token: '${PASS}'\n", map[string]string{"PASS": "p@ss$w0rd"}},
	{"v: ${VAL}\n", map[string]string{"VAL": "null"}},
	{"v: ${VAL}\n", map[string]string{"VAL": "true"}},
	{"v: ${VAL}\n", map[string]string{"VAL": "100"}},
	{"v: ${VAL}\n", map[string]string{"VAL": "0x10"}},
	{"v: ${VAL}\n", map[string]string{"VAL": "3.19"}},
	{"v: ${VAL}\n", map[string]string{"VAL": "yes"}},
	{"v: ${VAL}\n", map[string]string{"VAL": "a: b"}},
	{"v: ${VAL}\n", map[string]string{"VAL": "#x"}},
	{"v: ${VAL}\n", map[string]string{"VAL": " x"}},
	{"v: ${VAL}\n", map[string]string{"VAL": "x "}},
	{"v: ${VAL}\n", map[string]string{"VAL": "&anc"}},
	{"v: ${VAL}\n", map[string]string{"VAL": "x\ny"}},
	{"v: ${VAL}\n", map[string]string{"VAL": "a b:c\"d"}},
	{"v: ${UNSET:-x$TAG}\n", map[string]string{"TAG": "3.19"}},
	{"v: ${UNSET:-${OTHER}}\n", map[string]string{"OTHER": "o"}},
	{"v: ${SET:-x$UNSET}\n", map[string]string{"SET": "s"}},
	{"v: a$$b\n", nil},
	{"v: 100$\n", nil},
	{"v: $-d\n", nil},
	{"v: ${TRAP}\n", map[string]string{"TRAP": "${OTHER}", "OTHER": "literal"}},
	{"env: [$A, b]\n", map[string]string{"A": "3.19"}},
	{"env: [\"E1=${PASS}\"]\n", map[string]string{"PASS": "p@ss$w0rd"}},
	{"x: {a: $A, b: two}\n", map[string]string{"A": "1"}},
	{"v: &anc ${A}\n", map[string]string{"A": "1"}},
	{"v: &anc \"dq ${A}\"\n", map[string]string{"A": "1"}},
	{"v: ${A}\r\n", map[string]string{"A": "1"}},
	{"kéy: ${A}\n", map[string]string{"A": "1"}},
	{"a: ${A}\nb: ${B}\nc: ${A}\n", map[string]string{"A": "1", "B": "2"}},
	{"v: ${VAL}\n", map[string]string{"VAL": "a\u0085b"}},
	{"v: \"${VAL}\"\n", map[string]string{"VAL": "a\u0085b"}},
	{"v: ${VAL}\n", map[string]string{"VAL": "a\u2028b"}},
	{"v: ${VAL}\n", map[string]string{"VAL": "a\u2029b"}},
	{"v: ${VAL}\n", map[string]string{"VAL": "a\x7fb"}},
	{"v: ${VAL}\n", map[string]string{"VAL": "a\u0080b\u009fc"}},
	{"command: [echo, $ARGS]\n", map[string]string{"ARGS": "a,b"}},
	{"env: [$A]\n", map[string]string{"A": "a: b"}},
	{"env: [$A]\n", map[string]string{"A": "[x]"}},
	{"env: [$A, b]\n", map[string]string{"A": "x,y"}},
	{"v: nginx:alpine\n", nil},
}

// TestNativePipelineIdentity is the core qualification: resolving a document
// at deploy time and storing the result must be an exact identity through the
// target's parse-then-interpolate pipeline. The rendered document re-entered
// through nativePipeline resolves to the same value at the same path as the
// authored document interpolated directly.
func TestNativePipelineIdentity(t *testing.T) {
	for _, tc := range roundTripCorpus {
		t.Run(tc.doc, func(t *testing.T) {
			res, err := Render([]byte(tc.doc), tc.env, nil)
			if err != nil {
				t.Fatalf("Render(%q): %v", tc.doc, err)
			}
			authoredValues, _ := nativePipeline(t, tc.doc, tc.env)
			renderedValues, _ := nativePipeline(t, string(res.Rendered), tc.env)
			if !reflect.DeepEqual(authoredValues, renderedValues) {
				t.Errorf("pipeline identity broke for %q\n authored = %v\n rendered = %v", tc.doc, authoredValues, renderedValues)
			}
		})
	}
}

// TestRenderedEmptyIsStrNotNull covers F2 at the stored-type level: an empty
// resolution is stored as a present-but-empty YAML string, never a null, so a
// null env entry and an empty env entry are indistinguishable on the target and
// both read as "" rather than vanishing from the container environment.
func TestRenderedEmptyIsStrNotNull(t *testing.T) {
	cases := []struct {
		doc string
		env map[string]string
	}{
		{"v: ${EMPTY}\n", map[string]string{"EMPTY": ""}},
		{"v: ${UNSET}\n", nil},
		{"v: ${EMPTY:+w}\n", map[string]string{"EMPTY": ""}},
	}
	for _, tc := range cases {
		res, err := Render([]byte(tc.doc), tc.env, nil)
		if err != nil {
			t.Fatalf("Render(%q): %v", tc.doc, err)
		}
		_, tags := nativePipeline(t, string(res.Rendered), tc.env)
		if tag, ok := tags["$.v"]; !ok || tag != "!!str" {
			t.Errorf("Render(%q) stored $.v with tag %q (present=%v), want !!str", tc.doc, tag, ok)
		}
	}
}

// TestRoundTripDollarFreeByteIdentical preserves the legacy guarantee: a
// document with no dollar sign is stored byte-for-byte, so existing configs
// that never used injection are untouched.
func TestRoundTripDollarFreeByteIdentical(t *testing.T) {
	docs := []string{
		"services:\n  web:\n    image: nginx:alpine # pinned\n",
		"v: 100\nflag: true\nnothing: null\n",
		"v: |\n  block scalar\n  stays literal\n",
		"v: multi\n  line plain\n",
	}
	for _, doc := range docs {
		res := renderOne(t, doc, map[string]string{"TAG": "3.19"})
		if string(res.Rendered) != doc {
			t.Errorf("Render(%q) = %q, want byte-identical", doc, res.Rendered)
		}
		if len(res.Referenced) != 0 || len(res.Warnings) != 0 {
			t.Errorf("Render(%q) refs = %v warnings = %v, want none", doc, res.Referenced, res.Warnings)
		}
	}
}
