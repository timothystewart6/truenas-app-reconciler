// Package interp renders a Compose document with deployment-time variable
// injection, the mechanism documented in docs/entrypoint.md.
//
// Resolution runs the same interpolation engine Docker Compose uses
// (github.com/compose-spec/compose-go/v2/template, the release matched to the
// Compose version that parses stored files on the target) over each parsed
// YAML string value. The document is parsed first, exactly as Compose does
// before it interpolates: mapping keys, comments, and aliases are never
// interpolated, only string values are, and a reference inside a default,
// alternative, or required word resolves recursively just as the engine does.
// A document that is not valid YAML, a block scalar or tagged scalar carrying
// a reference, or a multi-line plain scalar carrying a reference is rejected
// with a clear error before any bytes are produced, so an invalid template
// can never reach a stored file or an app.
//
// Rendering is YAML-aware at the serialization boundary. Each resolved value
// is escaped so the target's Compose re-parse is an exact identity (every
// dollar sign inside a rendered value is doubled), then re-serialized with
// this package's pinned YAML library and re-parsed before storage so the
// stored token recovers the exact string. Double- and single-quoted scalars
// are re-encoded canonically in their own style, a single-quoted value keeps
// that style only when it yields a single-line token that round-trips
// exactly, and a plain scalar stays plain only when the identity holds
// outside a flow collection, where a value is always quoted so its bytes
// cannot split or reshape the collection. A value the representation cannot
// carry, such as invalid UTF-8, fails closed. An empty resolution renders as
// "" rather than a null, so a container sees a present-but-empty variable
// the way Compose reports it.
//
// Errors and warnings name variables and line numbers only. They never carry
// resolved values, engine reason text, or document bytes. Reserved variables,
// passed by the caller, are a hard error if referenced anywhere in the
// document, including inside words. The packaged command reserves its own
// TRUENAS_* connection settings so a Compose file can never interpolate
// credentials into a stored file or an outcome line.
package interp

import (
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/compose-spec/compose-go/v2/template"
	"github.com/sirupsen/logrus"
	"gopkg.in/yaml.v3"
)

// Result is the outcome of rendering one Compose document.
type Result struct {
	// Rendered is the document with every variable reference resolved and
	// every dollar sign inside a rendered value doubled, ready to be stored on
	// the target and re-parsed there as an exact identity. Keys, comments, and
	// text outside rendered values keep their literal bytes.
	Rendered []byte
	// Referenced lists every variable name the document referenced, sorted
	// and deduplicated, whether or not it had a value, including names inside
	// words. The caller uses it to redact resolved values from outcome output.
	Referenced []string
	// Warnings names each plain reference that had no value, deduplicated in
	// first-occurrence order. Each warning carries the variable name only.
	Warnings []string
}

// renderer carries one Render call's state.
type renderer struct {
	doc        []byte
	env        map[string]string
	reserved   map[string]bool
	lineStarts []int
	refs       []string
	seen       map[string]bool
	warns      []string
	warned     map[string]bool
	reasons    map[string]string
	edits      []edit
	scanErr    error
}

// edit is one replacement of raw bytes [start, end) with repl.
type edit struct {
	start int
	end   int
	repl  string
}

// Render resolves every variable reference in doc against env and returns the
// deploy-stable rendered form. reserved names a set of variable names the
// document may never reference; any reference to one is an error. A nil env or
// reserved set is treated as empty.
func Render(doc []byte, env map[string]string, reserved map[string]bool) (Result, error) {
	if env == nil {
		env = map[string]string{}
	}
	if reserved == nil {
		reserved = map[string]bool{}
	}
	restoreLogs := silenceEngineLogs()
	defer restoreLogs()

	var root yaml.Node
	if err := yaml.Unmarshal(doc, &root); err != nil {
		// The upstream parse error is deliberately not quoted: YAML errors can
		// echo document context, and the outcome log never carries file
		// content. An invalid template fails closed before any bytes are
		// produced.
		return Result{}, errors.New("desired Compose file is not valid YAML; refusing to render")
	}
	r := &renderer{
		doc:        doc,
		env:        env,
		reserved:   reserved,
		lineStarts: lineStarts(doc),
		seen:       map[string]bool{},
		warned:     map[string]bool{},
		reasons:    map[string]string{},
	}
	if root.Kind == yaml.DocumentNode && len(root.Content) > 0 {
		if err := r.walk(root.Content[0], root.Content[0].Line, false); err != nil {
			return Result{}, err
		}
	}
	if r.scanErr != nil {
		return Result{}, r.scanErr
	}
	out, err := r.applyEdits()
	if err != nil {
		return Result{}, err
	}
	// Fail closed against splice bugs: the rendered bytes must re-parse as
	// YAML before they can be stored or digested.
	var check yaml.Node
	if err := yaml.Unmarshal(out, &check); err != nil {
		return Result{}, errors.New("rendered Compose document failed YAML re-parse; refusing to store unverifiable bytes")
	}
	sort.Strings(r.refs)
	return Result{Rendered: out, Referenced: r.refs, Warnings: r.warns}, nil
}

// FromEnv builds the interpolation variable map from a process environment
// slice of KEY=VALUE entries. Entries without an equals sign or with an empty
// key are skipped. A variable set to the empty value is kept, so set-but-empty
// stays distinct from unset.
func FromEnv(environ []string) map[string]string {
	env := make(map[string]string, len(environ))
	for _, entry := range environ {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || key == "" {
			continue
		}
		env[key] = value
	}
	return env
}

// EscapeDollars doubles every dollar sign in s so a later Compose re-parse of
// the result is an exact identity. Callers use it to add the escaped form of
// a resolved value to a redaction set, because the rendered document stores
// that form.
func EscapeDollars(s string) string {
	var out strings.Builder
	out.Grow(len(s) + 8)
	for i := 0; i < len(s); i++ {
		if s[i] == '$' {
			out.WriteString("$$")
			continue
		}
		out.WriteByte(s[i])
	}
	return out.String()
}

// silenceEngineLogs redirects the interpolation engine's logrus channel to
// discard for the duration of one Render and restores the previous output
// afterward, returning the restore function. The engine logs unset-variable
// warnings for references inside default, alternative, and required words
// through the process-wide logrus standard logger regardless of the
// WithoutLogging option, in its own unstructured format. This renderer collects
// the same warnings from its scan and reports them in its own format, so the
// engine channel is silenced while rendering. compose-go hardcodes the standard
// logger, so the channel cannot be scoped to a private logger; Render is only
// ever called sequentially, so the transient redirect never overlaps another
// logrus user and later logging keeps working.
func silenceEngineLogs() func() {
	previous := logrus.StandardLogger().Out
	logrus.SetOutput(io.Discard)
	return func() { logrus.SetOutput(previous) }
}

// walk visits every node that can carry an interpolated value. Mapping values
// and sequence items are string values to Compose and are rendered; mapping
// keys, comments, and alias nodes are never interpolated and are skipped,
// matching the engine's parse-before-interpolate behavior.
func (r *renderer) walk(n *yaml.Node, indentLine int, flow bool) error {
	switch n.Kind {
	case yaml.MappingNode:
		childFlow := n.Style&yaml.FlowStyle != 0
		for i := 0; i+1 < len(n.Content); i += 2 {
			if err := r.walk(n.Content[i+1], n.Content[i].Line, childFlow); err != nil {
				return err
			}
		}
	case yaml.SequenceNode:
		childFlow := n.Style&yaml.FlowStyle != 0
		for _, item := range n.Content {
			if err := r.walk(item, item.Line, childFlow); err != nil {
				return err
			}
		}
	case yaml.ScalarNode:
		return r.renderScalar(n, indentLine, flow)
	}
	return nil
}

// renderScalar resolves one scalar value node carrying a reference and records
// the edit that replaces its raw span with the re-serialized rendered form.
func (r *renderer) renderScalar(n *yaml.Node, indentLine int, flow bool) error {
	if !strings.Contains(n.Value, "$") {
		return nil
	}
	line := n.Line
	// Fail closed on value syntax this boundary does not re-serialize.
	if n.Style&(yaml.LiteralStyle|yaml.FoldedStyle) != 0 {
		return fmt.Errorf("line %d: block scalar references are not supported; rewrite the value as a plain, single-quoted, or double-quoted scalar", line)
	}
	if n.Style&yaml.TaggedStyle != 0 {
		return fmt.Errorf("line %d: tagged scalar references are not supported; remove the explicit tag or quote the value", line)
	}
	r.scan(n.Value, line)
	if r.scanErr != nil {
		return r.scanErr
	}
	lookup := func(name string) (string, bool) {
		if r.reserved[name] {
			// Defense in depth: a reserved name the scan somehow missed blanks
			// instead of resolving into the document.
			return "", false
		}
		value, ok := r.env[name]
		return value, ok
	}
	rendered, err := template.SubstituteWithOptions(n.Value, lookup, template.WithoutLogging)
	if err != nil {
		return interpolationError(err, r.reasons, line)
	}
	escaped := EscapeDollars(rendered)
	repl, serErr := encodeScalar(n.Style, escaped, flow)
	if serErr != nil {
		// The emitter error is deliberately not quoted: it can carry document
		// context. An unserializable value fails closed before any bytes are
		// stored, naming only the line.
		return fmt.Errorf("line %d: rendered value cannot be serialized as YAML; refusing to store unverifiable bytes", line)
	}
	start, end, err := r.valueSpan(n, indentLine, flow)
	if err != nil {
		return err
	}
	// Verify a plain span against the parsed value: a mismatch means the span
	// scan mislocated the value, so fail closed instead of splicing blind.
	if n.Style&(yaml.DoubleQuotedStyle|yaml.SingleQuotedStyle) == 0 && string(r.doc[start:end]) != n.Value {
		return fmt.Errorf("line %d: value syntax is not supported for rendering; quote the value", line)
	}
	r.edits = append(r.edits, edit{start: start, end: end, repl: repl})
	return nil
}

// interpolationError maps an engine error to a sanitized message. The engine's
// InvalidTemplateError carries the matched document text and its
// MissingRequiredError carries an interpolated reason that can contain
// resolved values; neither is ever quoted. The required message uses the raw
// authored reason word captured by the scan.
func interpolationError(err error, reasons map[string]string, line int) error {
	var invalid *template.InvalidTemplateError
	var required *template.MissingRequiredError
	switch {
	case errors.As(err, &invalid):
		return fmt.Errorf("line %d: invalid variable expression", line)
	case errors.As(err, &required):
		msg := fmt.Sprintf("line %d: required variable %q is missing a value", line, required.Variable)
		if word, ok := reasons[required.Variable]; ok {
			msg += ": " + word
		}
		return errors.New(msg)
	default:
		return fmt.Errorf("line %d: variable interpolation failed", line)
	}
}

// scan walks a value's text with the engine's grammar and records reference
// metadata: every referenced name, every plain unset reference for a warning,
// and the first raw authored reason word per required variable. It never
// resolves values and never quotes document text.
func (r *renderer) scan(text string, line int) {
	i := 0
	for i < len(text) {
		if text[i] != '$' {
			i++
			continue
		}
		if i+1 >= len(text) {
			return // trailing lone dollar: preserved by the engine, not a reference
		}
		if text[i+1] == '$' {
			i += 2 // escaped dollar, not a reference
			continue
		}
		if text[i+1] != '{' {
			if isNameStart(text[i+1]) {
				j := i + 1
				for j < len(text) && isNameChar(text[j]) {
					j++
				}
				r.record(text[i+1:j], line, true, "", "")
				i = j
				continue
			}
			i++ // lone dollar before punctuation: preserved, not a reference
			continue
		}
		close := findClosingBrace(text, i)
		if close < 0 {
			// Unbalanced expression. The engine fails closed on a truly
			// unterminated one, but a stray brace can let its greedy match
			// resolve it. Recover the leading name and word references so
			// reserved detection and redaction err toward over-recording,
			// then resume after the first closing brace so a reserved
			// reference behind the expression is still caught. The engine
			// call decides the outcome; the scan only ever over-records.
			rest := text[i+2:]
			end := strings.IndexByte(rest, '}')
			if end < 0 {
				if name, op, word, ok := splitBraced(rest); ok {
					r.record(name, line, op == "", op, word)
					if word != "" {
						r.scan(word, line)
					}
				}
				return
			}
			if name, op, word, ok := splitBraced(rest[:end]); ok {
				r.record(name, line, op == "", op, word)
				if word != "" {
					r.scan(word, line)
				}
			}
			i = i + 2 + end + 1
			continue
		}
		name, op, word, ok := splitBraced(text[i+2 : close])
		if !ok {
			return // invalid expression: the engine call fails closed on it
		}
		r.record(name, line, op == "", op, word)
		if word != "" {
			r.scan(word, line) // words resolve recursively, exactly as the engine does
		}
		i = close + 1
	}
}

// record collects one scanned reference. barePath marks the references the
// engine resolves through its plain lookup (a bare $NAME or a braced ${NAME}
// without an operator), which blank and warn when the name is unset.
func (r *renderer) record(name string, line int, barePath bool, op, word string) {
	if r.scanErr != nil {
		return
	}
	if r.reserved[name] {
		r.scanErr = fmt.Errorf("line %d: reserved variable %q may not be referenced in a Compose document", line, name)
		return
	}
	if !r.seen[name] {
		r.seen[name] = true
		r.refs = append(r.refs, name)
	}
	if barePath {
		if _, ok := r.env[name]; !ok && !r.warned[name] {
			r.warned[name] = true
			r.warns = append(r.warns, fmt.Sprintf("variable %q is not set; substituting an empty value", name))
		}
	}
	if op == ":?" || op == "?" {
		if _, ok := r.reasons[name]; !ok {
			r.reasons[name] = word // raw authored guidance, never a resolved value
		}
	}
}

// findClosingBrace mirrors the engine's brace-balanced closing scan starting
// at the dollar sign: an opening brace lifts the depth and skips the character
// after it, and the first depth-zero closing brace ends the expression.
func findClosingBrace(text string, from int) int {
	depth := 0
	for i := from; i < len(text); i++ {
		switch text[i] {
		case '}':
			depth--
			if depth == 0 {
				return i
			}
		case '{':
			depth++
			i++
		}
	}
	return -1
}

// splitBraced splits braced expression content into its name, operator, and
// raw word. The operator is the earliest occurrence, preferring a two-character
// form at a position over a one-character form. Content that does not start
// with a valid name or carries no valid operator is reported invalid, matching
// the engine, which rejects such expressions outright.
func splitBraced(content string) (name, op, word string, ok bool) {
	j := 0
	if j >= len(content) || !isNameStart(content[j]) {
		return "", "", "", false
	}
	for j < len(content) && isNameChar(content[j]) {
		j++
	}
	name = content[:j]
	if j == len(content) {
		return name, "", "", true
	}
	for p := j; p < len(content); p++ {
		if p+1 < len(content) {
			two := content[p : p+2]
			if two == ":-" || two == ":?" || two == ":+" {
				return name, two, content[p+2:], true
			}
		}
		if one := content[p]; one == '-' || one == '?' || one == '+' {
			return name, string(one), content[p+1:], true
		}
	}
	return name, "", "", false
}

// encodeScalar re-serializes one escaped rendered value in its node's YAML
// style. A plain scalar stays plain only when the escaped value round-trips
// exactly as a YAML string and the value is not inside a flow collection, where
// a plain scalar is ambiguous at a comma, bracket, or brace and a value such as
// "a,b" would be split into separate list elements on the target's re-parse.
// Quoted scalars are re-encoded through yaml.v3's own emitter, the same library
// the target parser uses, so every escape is exactly what the target reads back,
// including line separators and C1 controls that a hand-rolled escaper would
// emit raw and the target would fold or reject. A single-quoted value is kept
// single-quoted only when that style yields a single-line token that round-trips
// exactly; otherwise the value is rendered double-quoted, which represents every
// string on one line. A value the emitter cannot serialize, such as invalid
// UTF-8, is reported so the caller fails closed before any bytes are stored.
func encodeScalar(style yaml.Style, escaped string, flow bool) (string, error) {
	if !flow && style&(yaml.DoubleQuotedStyle|yaml.SingleQuotedStyle) == 0 && plainSafe(escaped) {
		return escaped, nil
	}
	if style&yaml.SingleQuotedStyle != 0 {
		if token, err := emitScalar(escaped, yaml.SingleQuotedStyle); err == nil &&
			!strings.Contains(token, "\n") && scalarRoundTrips(escaped, token) {
			return token, nil
		}
	}
	token, err := emitScalar(escaped, yaml.DoubleQuotedStyle)
	if err != nil {
		return "", err
	}
	if !scalarRoundTrips(escaped, token) {
		return "", fmt.Errorf("rendered value did not round-trip")
	}
	return token, nil
}

// emitScalar serializes s as one YAML scalar token in the given style using
// yaml.v3's own emitter, so the escaping matches the target parser exactly. The
// double-quoted style always yields a single-line token; the single-quoted style
// may span lines for a value carrying line breaks, which encodeScalar rejects
// for splicing and re-renders double-quoted.
func emitScalar(s string, style yaml.Style) (string, error) {
	node := yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: s, Style: style}
	doc := yaml.Node{Kind: yaml.DocumentNode}
	doc.Content = []*yaml.Node{&node}
	var buf strings.Builder
	enc := yaml.NewEncoder(&buf)
	if err := enc.Encode(&doc); err != nil {
		return "", err
	}
	if err := enc.Close(); err != nil {
		return "", err
	}
	return strings.TrimSpace(buf.String()), nil
}

// scalarRoundTrips reports whether the serialized token re-parses to exactly s
// as a string scalar under the same YAML parser Compose uses on the target. This
// is the per-scalar identity assertion: a character the target would fold,
// reject, or mistype fails here instead of silently corrupting the stored file.
func scalarRoundTrips(s, token string) bool {
	var n yaml.Node
	if err := yaml.Unmarshal([]byte("probe: "+token), &n); err != nil {
		return false
	}
	if n.Kind != yaml.DocumentNode || len(n.Content) != 1 {
		return false
	}
	m := n.Content[0]
	if m.Kind != yaml.MappingNode || len(m.Content) != 2 {
		return false
	}
	v := m.Content[1]
	return v.Kind == yaml.ScalarNode && v.Tag == "!!str" && v.Value == s
}

// plainSafe reports whether the escaped value can stay a plain scalar: it must
// parse back as exactly itself with a string tag under the same YAML parser
// Compose uses. Values that would mistype as null, bool, int, or float, that
// a comment would truncate, that leading or trailing whitespace would strip,
// or that carry indicator characters are rejected and rewritten quoted. The
// lowercase-bool guard also rejects the YAML 1.1 spellings (yes, no, on, off,
// y, n) that this parser keeps as strings but another parser on the target
// stack may still read as booleans.
func plainSafe(s string) bool {
	if s == "" {
		return false
	}
	switch strings.ToLower(s) {
	case "yes", "no", "on", "off", "y", "n", "true", "false", "null":
		return false
	}
	var n yaml.Node
	if err := yaml.Unmarshal([]byte("probe: "+s), &n); err != nil {
		return false
	}
	if n.Kind != yaml.DocumentNode || len(n.Content) != 1 {
		return false
	}
	m := n.Content[0]
	if m.Kind != yaml.MappingNode || len(m.Content) != 2 {
		return false
	}
	v := m.Content[1]
	return v.Kind == yaml.ScalarNode && v.Tag == "!!str" && v.Value == s
}

// valueSpan locates the raw byte span [start, end) of one scalar value in the
// document, after any explicit tag and anchor prefixes, and verifies the span
// against the parsed value.
func (r *renderer) valueSpan(n *yaml.Node, indentLine int, flow bool) (int, int, error) {
	line := n.Line
	lineBytes := r.lineBytes(line)
	col, err := runeColToByte(lineBytes, n.Column)
	if err != nil {
		return 0, 0, fmt.Errorf("line %d: value position is not locatable", line)
	}
	pos := r.lineStarts[line-1] + col
	// Skip explicit tag and anchor prefixes, in either order; the prefixes are
	// preserved because the replacement starts after them.
	for pos < len(r.doc) && (r.doc[pos] == '!' || r.doc[pos] == '&') {
		for pos < len(r.doc) && r.doc[pos] != ' ' && r.doc[pos] != '\t' {
			pos++
		}
		for pos < len(r.doc) && (r.doc[pos] == ' ' || r.doc[pos] == '\t') {
			pos++
		}
	}
	switch {
	case n.Style&yaml.DoubleQuotedStyle != 0:
		end, err := r.doubleQuoteSpan(pos)
		if err != nil {
			return 0, 0, err
		}
		return pos, end, nil
	case n.Style&yaml.SingleQuotedStyle != 0:
		end, err := r.singleQuoteSpan(pos)
		if err != nil {
			return 0, 0, err
		}
		return pos, end, nil
	default:
		return r.plainSpan(n, pos, indentLine, flow)
	}
}

// doubleQuoteSpan scans from the opening quote to the closing quote, honoring
// backslash escapes. It may span lines.
func (r *renderer) doubleQuoteSpan(pos int) (int, error) {
	for i := pos + 1; i < len(r.doc); {
		switch r.doc[i] {
		case '\\':
			i += 2
			continue
		case '"':
			return i + 1, nil
		}
		i++
	}
	return 0, fmt.Errorf("unclosed double-quoted scalar")
}

// singleQuoteSpan scans from the opening quote to the closing quote, honoring
// doubled single quotes. It may span lines.
func (r *renderer) singleQuoteSpan(pos int) (int, error) {
	for i := pos + 1; i < len(r.doc); {
		if r.doc[i] == '\'' {
			if i+1 < len(r.doc) && r.doc[i+1] == '\'' {
				i += 2
				continue
			}
			return i + 1, nil
		}
		i++
	}
	return 0, fmt.Errorf("unclosed single-quoted scalar")
}

// plainSpan scans a plain scalar value to its end. In a block context the span
// ends at a comment, a flow indicator of a flow parent, or the end of the
// line; a continuation line makes the scalar multi-line, which this boundary
// does not re-serialize, so a reference there fails closed. In a flow context
// the span ends at a flow indicator, and reaching the end of the line fails
// closed.
func (r *renderer) plainSpan(n *yaml.Node, pos, indentLine int, flow bool) (int, int, error) {
	line := n.Line
	start := pos
	lastNonWS := pos - 1
	for pos < len(r.doc) {
		c := r.doc[pos]
		if c == '\n' || c == '\r' {
			if flow {
				return 0, 0, fmt.Errorf("line %d: multi-line plain scalar references are not supported; quote the value", line)
			}
			if r.hasContinuation(line, indentLine) {
				return 0, 0, fmt.Errorf("line %d: multi-line plain scalar references are not supported; quote the value", line)
			}
			return start, trimRightSpan(r.doc, pos, lastNonWS), nil
		}
		if (c == ' ' || c == '\t') && pos+1 < len(r.doc) && r.doc[pos+1] == '#' {
			return start, trimRightSpan(r.doc, pos, lastNonWS), nil
		}
		if flow && (c == ',' || c == '[' || c == ']' || c == '{' || c == '}') {
			return start, pos, nil
		}
		if c != ' ' && c != '\t' {
			lastNonWS = pos
		}
		pos++
	}
	return start, trimRightSpan(r.doc, pos, lastNonWS), nil
}

// trimRightSpan returns the span end at pos, trimmed back over trailing
// whitespace but never before the last non-whitespace byte plus one.
func trimRightSpan(doc []byte, pos, lastNonWS int) int {
	end := pos
	if end > len(doc) {
		end = len(doc)
	}
	for end > lastNonWS+1 && (doc[end-1] == ' ' || doc[end-1] == '\t' || doc[end-1] == '\r') {
		end--
	}
	if end < lastNonWS+1 {
		end = lastNonWS + 1
	}
	return end
}

// hasContinuation reports whether a plain scalar starting on line starts a
// multi-line value: any later non-blank line indented deeper than the anchor
// line's first character continues the scalar.
func (r *renderer) hasContinuation(line, indentLine int) bool {
	anchorOffset := firstNonWS(r.lineBytes(indentLine))
	for l := line + 1; l <= len(r.lineStarts); l++ {
		lb := r.lineBytes(l)
		if firstNonWS(lb) == -1 {
			continue // blank line: still a continuation candidate
		}
		return firstNonWS(lb) > anchorOffset
	}
	return false
}

// applyEdits splices every recorded replacement into the document, in reverse
// document order so earlier offsets stay valid.
func (r *renderer) applyEdits() ([]byte, error) {
	sort.SliceStable(r.edits, func(i, j int) bool { return r.edits[i].start > r.edits[j].start })
	out := r.doc
	for _, e := range r.edits {
		next := make([]byte, 0, len(out)+len(e.repl))
		next = append(next, out[:e.start]...)
		next = append(next, e.repl...)
		next = append(next, out[e.end:]...)
		out = next
	}
	return out, nil
}

// lineBytes returns the raw bytes of one 1-based line without its terminator.
func (r *renderer) lineBytes(line int) []byte {
	if line < 1 || line > len(r.lineStarts) {
		return nil
	}
	start := r.lineStarts[line-1]
	end := len(r.doc)
	if line < len(r.lineStarts) {
		end = r.lineStarts[line]
	}
	b := r.doc[start:end]
	if len(b) > 0 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	if len(b) > 0 && b[len(b)-1] == '\r' {
		b = b[:len(b)-1]
	}
	return b
}

// lineStarts returns the byte offset of each 1-based line of doc.
func lineStarts(doc []byte) []int {
	starts := []int{0}
	for i := 0; i < len(doc); i++ {
		if doc[i] == '\n' {
			starts = append(starts, i+1)
		}
	}
	return starts
}

// runeColToByte converts a 1-based rune column on a line to a byte offset.
// yaml.v3 reports columns in runes, not bytes.
func runeColToByte(line []byte, col int) (int, error) {
	if col < 1 {
		return 0, fmt.Errorf("column %d", col)
	}
	pos := 0
	for i := 0; i < col-1; i++ {
		if pos >= len(line) {
			return 0, fmt.Errorf("column %d beyond line", col)
		}
		_, size := utf8.DecodeRune(line[pos:])
		pos += size
	}
	return pos, nil
}

// firstNonWS returns the byte offset of the first non-space, non-tab byte, or
// -1 for a blank line.
func firstNonWS(line []byte) int {
	for i := 0; i < len(line); i++ {
		if line[i] != ' ' && line[i] != '\t' {
			return i
		}
	}
	return -1
}

func isNameStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isNameChar(c byte) bool {
	return isNameStart(c) || (c >= '0' && c <= '9')
}
