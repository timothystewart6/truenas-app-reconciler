// Package interp renders a Compose document with deployment-time variable
// injection, the mechanism documented in docs/entrypoint.md. It implements a
// single-pass, left-to-right subset of Docker Compose interpolation over an
// explicit variable map supplied by the caller:
//
//	$VAR           a bare reference
//	${VAR}         a braced reference
//	${VAR:-word}   default when unset or empty
//	${VAR-word}    default when unset only
//	${VAR:?msg}    error when unset or empty
//	${VAR?msg}     error when unset only
//	${VAR:+word}   word when set and non-empty
//	${VAR+word}    word when set, even to the empty value
//	$$             a literal dollar sign
//
// A variable set to the empty value is distinct from an unset variable: :- and
// :? treat the empty value as unset, while - and ? do not. A plain reference
// to an unset variable resolves to the empty value and records a warning that
// names only the variable, matching Compose. A required reference (:? and ?)
// with no value is a hard error.
//
// Three guarantees shape the rendering:
//
//   - Single pass. Resolved values are never rescanned, so a value containing
//     $VAR or ${OTHER} stays literal text in the output. A nested ${ inside a
//     default, alternative, or required word is rejected with a clear error
//     instead of diverging from Compose's nesting rules.
//   - Deploy-stable escaping. TrueNAS re-parses the stored Compose file with
//     docker compose on every up and redeploy, so every dollar sign in the
//     rendered output is doubled. That makes deploy-time interpolation an
//     exact identity: the running containers see exactly the resolved values
//     regardless of the target's own environment or .env file. The dataset
//     file is therefore the rendered form, not the authored form. The
//     invariant is that every $ in Rendered is part of a $$ pair.
//   - No leakage. Errors and warnings name variables and line numbers only.
//     They never carry resolved values or document text.
//
// Reserved variables, passed by the caller, are a hard error if referenced
// anywhere in the document. The packaged command reserves its own TRUENAS_*
// connection settings so a Compose file can never interpolate credentials
// into a stored file or an outcome line.
package interp

import (
	"fmt"
	"sort"
	"strings"
)

// Result is the outcome of rendering one Compose document.
type Result struct {
	// Rendered is the document with every variable reference resolved and
	// every dollar sign in the output doubled, ready to be stored on the
	// target and re-parsed there as an exact identity.
	Rendered []byte
	// Referenced lists every variable name the document referenced, sorted
	// and deduplicated, whether or not it had a value. The caller uses it to
	// redact resolved values from outcome output.
	Referenced []string
	// Warnings names each plain reference that had no value, deduplicated in
	// first-occurrence order. Each warning carries the variable name only.
	Warnings []string
}

// Render resolves every variable reference in doc against env and returns the
// deploy-stable rendered form. reserved names a set of variable names the
// document may never reference; any reference to one is an error. A nil env or
// reserved set is treated as empty.
func Render(doc []byte, env map[string]string, reserved map[string]bool) (Result, error) {
	if env == nil {
		env = map[string]string{}
	}
	var out strings.Builder
	out.Grow(len(doc))
	var refs []string
	seenRef := map[string]bool{}
	var warns []string
	warned := map[string]bool{}

	resolve := func(name string, line int) (string, error) {
		if reserved[name] {
			return "", fmt.Errorf("line %d: reserved variable %q may not be referenced in a Compose document", line, name)
		}
		if !seenRef[name] {
			seenRef[name] = true
			refs = append(refs, name)
		}
		return "", nil
	}
	warn := func(name string) {
		if !warned[name] {
			warned[name] = true
			warns = append(warns, fmt.Sprintf("variable %q is not set; substituting an empty value", name))
		}
	}

	line := 1
	for i := 0; i < len(doc); {
		c := doc[i]
		if c == '\n' {
			line++
			out.WriteByte(c)
			i++
			continue
		}
		if c != '$' {
			out.WriteByte(c)
			i++
			continue
		}
		// A trailing dollar sign is not a valid expression and is preserved
		// verbatim, matching Compose, then escaped by the final pass.
		if i+1 >= len(doc) {
			out.WriteByte('$')
			i++
			continue
		}
		if doc[i+1] == '$' {
			out.WriteByte('$')
			i += 2
			continue
		}
		if doc[i+1] != '{' {
			if isNameStart(doc[i+1]) {
				j := i + 1
				for j < len(doc) && isNameChar(doc[j]) {
					j++
				}
				name := string(doc[i+1 : j])
				if _, err := resolve(name, line); err != nil {
					return Result{}, err
				}
				if value, ok := env[name]; ok {
					out.WriteString(value)
				} else {
					warn(name)
				}
				i = j
				continue
			}
			// An invalid expression such as a lone dollar before punctuation
			// is preserved verbatim, matching Compose.
			out.WriteByte('$')
			i++
			continue
		}
		// Braced form: ${...}
		j := i + 2
		nameStart := j
		for j < len(doc) && isNameChar(doc[j]) {
			j++
		}
		name := string(doc[nameStart:j])
		if name == "" {
			return Result{}, fmt.Errorf("line %d: a braced variable reference has an empty name", line)
		}
		if j >= len(doc) {
			return Result{}, fmt.Errorf("line %d: unterminated braced variable reference for %q", line, name)
		}
		if _, err := resolve(name, line); err != nil {
			return Result{}, err
		}
		value, set := env[name]
		switch doc[j] {
		case '}':
			if set {
				out.WriteString(value)
			} else {
				warn(name)
			}
			i = j + 1
		case ':':
			if j+1 >= len(doc) {
				return Result{}, fmt.Errorf("line %d: unterminated braced variable reference for %q", line, name)
			}
			op := doc[j+1]
			if op != '-' && op != '+' && op != '?' {
				return Result{}, fmt.Errorf("line %d: braced variable reference for %q uses an unsupported operator", line, name)
			}
			word, end, err := parseWord(doc, j+2, line, name)
			if err != nil {
				return Result{}, err
			}
			empty := !set || value == ""
			switch op {
			case '-':
				if empty {
					out.WriteString(word)
				} else {
					out.WriteString(value)
				}
			case '+':
				if !empty {
					out.WriteString(word)
				}
			case '?':
				if empty {
					return Result{}, requiredError(line, name, word)
				}
				out.WriteString(value)
			}
			i = end + 1
		case '-', '+', '?':
			word, end, err := parseWord(doc, j+1, line, name)
			if err != nil {
				return Result{}, err
			}
			switch doc[j] {
			case '-':
				if !set {
					out.WriteString(word)
				} else {
					out.WriteString(value)
				}
			case '+':
				if set {
					out.WriteString(word)
				}
			case '?':
				if !set {
					return Result{}, requiredError(line, name, word)
				}
				out.WriteString(value)
			}
			i = end + 1
		case '\n':
			return Result{}, fmt.Errorf("line %d: unterminated braced variable reference for %q", line, name)
		default:
			return Result{}, fmt.Errorf("line %d: braced variable reference for %q has an unsupported character after the name", line, name)
		}
	}
	sort.Strings(refs)
	return Result{
		Rendered:   escapeDollars([]byte(out.String())),
		Referenced: refs,
		Warnings:   warns,
	}, nil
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

// parseWord scans an operator word from a braced reference and returns the
// word and the index of its closing brace. A nested ${ inside the word is
// rejected: refusing is fail-closed and keeps the rendering single pass.
func parseWord(doc []byte, from, line int, name string) (string, int, error) {
	var word strings.Builder
	for i := from; i < len(doc); i++ {
		c := doc[i]
		if c == '}' {
			return word.String(), i, nil
		}
		if c == '$' {
			if i+1 < len(doc) && doc[i+1] == '{' {
				return "", 0, fmt.Errorf("line %d: nested variable expressions inside the word of %q are not supported", line, name)
			}
			word.WriteByte(c)
			continue
		}
		word.WriteByte(c)
	}
	return "", 0, fmt.Errorf("line %d: unterminated braced variable reference for %q", line, name)
}

// requiredError reports a required reference with no value. The optional word
// is document-authored guidance, never a resolved value, so it may be quoted.
func requiredError(line int, name, word string) error {
	if word == "" {
		return fmt.Errorf("line %d: required variable %q is missing a value", line, name)
	}
	return fmt.Errorf("line %d: required variable %q is missing a value: %s", line, name, word)
}

// escapeDollars doubles every dollar sign in s so a later Compose re-parse of
// the output is an exact identity. The result satisfies the invariant that
// every $ it contains is part of a $$ pair.
func escapeDollars(s []byte) []byte {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '$' {
			out = append(out, '$', '$')
			continue
		}
		out = append(out, s[i])
	}
	return out
}

func isNameStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isNameChar(c byte) bool {
	return isNameStart(c) || (c >= '0' && c <= '9')
}
