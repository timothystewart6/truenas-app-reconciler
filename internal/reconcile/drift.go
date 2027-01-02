package reconcile

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/timothystewart6/truenas-app-reconciler/internal/truenas"
)

// Runtime drift detection compares the containers the app actually runs with
// the services the desired Compose document declares. The comparison is
// deliberately conservative: it only judges an app when the desired document
// parses inside a bounded, fully understood YAML subset and the app reports a
// non-empty container set. Anything outside the subset, or a document that
// declares Compose profiles, is indeterminate and skipped, because a wrong
// judgment causes redeploy churn and a skipped check only defers repair.
//
// The semantics this comparison relies on were source-verified against the
// pinned TS-25.10.10 middleware and are documented in docs/contract.md:
//
//   - app.query derives the app state from the live containers: any crashed
//     container makes the app CRASHED, any created or starting container makes
//     it DEPLOYING, at least one running container with nothing worse makes it
//     RUNNING, and anything else (including an app whose containers were all
//     removed) reports STOPPED with empty active workloads.
//   - container_details carries one entry per live container, keyed to its
//     Compose service through the com.docker.compose.service label, so scaled
//     replicas share one service name and a one-shot service that exited 0
//     reports state exited, not crashed.
//   - Removing every container of an app is therefore indistinguishable from
//     an operator stop at the API level, and the reconciler never starts a
//     stopped app. Removing the registration entirely makes the app disappear
//     from app.query, which the create path already recreates.

// expectedService is one Compose service the desired document declares and
// the app must run, with the number of containers Compose creates for it.
type expectedService struct {
	name     string
	replicas int
}

// errDriftIndeterminate marks a desired document the drift detector will not
// judge: it uses YAML or Compose constructs outside the verified subset, so
// the expected service set cannot be established without guessing.
var errDriftIndeterminate = errors.New("compose document is outside the runtime-drift subset")

// parseExpectedServices extracts the services and per-service container
// counts from a desired Compose document, reading only the bounded block-style
// YAML subset the drift detector understands: top-level mappings, the services
// mapping, the service-level profiles and deploy keys, and structural skipping
// of everything else. It returns errDriftIndeterminate for anything it cannot
// judge, including documents that declare Compose profiles, use anchors,
// aliases, merge keys, tags, flow mappings, block scalars for a consumed key,
// or multiple documents. A false indeterminate only skips drift detection; it
// never mutates.
func parseExpectedServices(desired []byte) ([]expectedService, error) {
	lines, err := scanDriftLines(desired)
	if err != nil {
		return nil, err
	}
	p := &driftParser{lines: lines}
	return p.parseDocument()
}

// driftLine is one structural line: its indentation width and its content with
// leading and trailing whitespace removed. Comments are not pre-stripped,
// because a comment inside a block scalar is content; comment stripping
// happens where a value is parsed.
type driftLine struct {
	indent int
	text   string
}

// scanDriftLines splits the document into structural lines, rejecting outright
// anything the subset forbids: tab indentation, document markers, and YAML
// anchors, aliases, merge keys, or tags in a value position. The anchor scan
// is quote-aware so a scalar that merely contains those characters is accepted.
func scanDriftLines(desired []byte) ([]driftLine, error) {
	text := strings.ReplaceAll(string(desired), "\r\n", "\n")
	var lines []driftLine
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimRight(raw, "\r")
		indent := 0
		for indent < len(line) && line[indent] == ' ' {
			indent++
		}
		rest := line[indent:]
		if rest == "" || rest[0] == '#' {
			continue
		}
		if rest[0] == '\t' {
			return nil, fmt.Errorf("%w: tab indentation", errDriftIndeterminate)
		}
		if rest == "---" || rest == "..." {
			return nil, fmt.Errorf("%w: document markers", errDriftIndeterminate)
		}
		if err := checkDriftMarkers(rest); err != nil {
			return nil, err
		}
		lines = append(lines, driftLine{indent: indent, text: strings.TrimSpace(rest)})
	}
	return lines, nil
}

// checkDriftMarkers rejects YAML anchors, aliases, merge keys, and tags in the
// positions where they carry meaning: a merge key in the key position, or a
// value or sequence item that begins with &, *, or !. It is quote-aware, so
// these characters inside a quoted scalar or later in a plain scalar are
// ordinary content. An alias anywhere would make the expected set depend on a
// definition the detector does not follow, and a tag or anchor could rename or
// retype a consumed value, so both are refused rather than guessed.
func checkDriftMarkers(text string) error {
	inSingle, inDouble := false, false
	// awaiting is true between a key colon or a sequence dash and the first
	// non-space character of the value or item, which is where a YAML anchor,
	// alias, or tag would appear if any were present.
	awaiting := false
	for i := 0; i < len(text); i++ {
		c := text[i]
		switch {
		case inSingle:
			if c == '\'' {
				inSingle = false
			}
		case inDouble:
			if c == '\\' {
				i++
			} else if c == '"' {
				inDouble = false
			}
		case c == '\'':
			inSingle = true
		case c == '"':
			inDouble = true
		case !awaiting && c == ':' && (i+1 == len(text) || text[i+1] == ' '):
			// Key position ends here; the value starts at the next non-space.
			key := strings.TrimSpace(text[:i])
			if key == "<<" {
				return fmt.Errorf("%w: merge key", errDriftIndeterminate)
			}
			awaiting = true
		case !awaiting && c == '-' && i+1 < len(text) && text[i+1] == ' ' && strings.TrimSpace(text[:i]) == "":
			// A sequence item: the item starts after the dash.
			awaiting = true
			i++
		case awaiting && c == ' ':
			// Still waiting for the first non-space character.
		case awaiting:
			if c == '&' || c == '*' || c == '!' {
				return fmt.Errorf("%w: %q marker", errDriftIndeterminate, string(c))
			}
			awaiting = false
		}
	}
	return nil
}

// driftParser walks the structural lines with a cursor.
type driftParser struct {
	lines []driftLine
	i     int
}

func (p *driftParser) cur() (driftLine, bool) {
	if p.i >= len(p.lines) {
		return driftLine{}, false
	}
	return p.lines[p.i], true
}

func (p *driftParser) done() bool { return p.i >= len(p.lines) }

// skipSubtree advances past every line indented deeper than minIndent, which
// is the whole subtree of the key at minIndent-1 regardless of its shape.
func (p *driftParser) skipSubtree(minIndent int) {
	for !p.done() && p.lines[p.i].indent > minIndent {
		p.i++
	}
}

// parseKeyLine splits a structural line into its key and value. The key ends
// at the first colon outside quotes that is followed by a space or end of
// line. The value has any trailing comment stripped, quote-aware.
func parseKeyLine(l driftLine) (key, value string, err error) {
	inSingle, inDouble := false, false
	colon := -1
	for i := 0; i < len(l.text); i++ {
		c := l.text[i]
		switch {
		case inSingle:
			if c == '\'' {
				inSingle = false
			}
		case inDouble:
			if c == '\\' {
				i++
			} else if c == '"' {
				inDouble = false
			}
		case c == '\'':
			inSingle = true
		case c == '"':
			inDouble = true
		case c == ':' && (i+1 == len(l.text) || l.text[i+1] == ' '):
			colon = i
			break
		}
	}
	if inSingle || inDouble {
		return "", "", fmt.Errorf("%w: unterminated quote", errDriftIndeterminate)
	}
	if colon <= 0 {
		return "", "", fmt.Errorf("%w: line %q is not a mapping key", errDriftIndeterminate, l.text)
	}
	key = strings.TrimSpace(l.text[:colon])
	if key == "" || strings.HasPrefix(key, "-") || strings.ContainsAny(key, " \t") {
		return "", "", fmt.Errorf("%w: key %q", errDriftIndeterminate, key)
	}
	value = strings.TrimSpace(l.text[colon+1:])
	value = stripTrailingComment(value)
	if !balancedFlowBrackets(value) {
		return "", "", fmt.Errorf("%w: unbalanced flow collection in %q", errDriftIndeterminate, l.text)
	}
	return key, value, nil
}

// balancedFlowBrackets reports whether the flow brackets outside quotes are
// balanced within the line. A flow collection that opens here and closes on a
// later line is legal YAML but defeats indent-based structural skipping, so an
// unbalanced line is indeterminate rather than risk misreading its continuation.
func balancedFlowBrackets(value string) bool {
	inSingle, inDouble := false, false
	curly, square := 0, 0
	for i := 0; i < len(value); i++ {
		c := value[i]
		switch {
		case inSingle:
			if c == '\'' {
				inSingle = false
			}
		case inDouble:
			if c == '\\' {
				i++
			} else if c == '"' {
				inDouble = false
			}
		case c == '\'':
			inSingle = true
		case c == '"':
			inDouble = true
		case c == '{':
			curly++
		case c == '[':
			square++
		case c == '}':
			curly--
			if curly < 0 || square < 0 {
				return false
			}
		case c == ']':
			square--
			if square < 0 || curly < 0 {
				return false
			}
		}
	}
	return curly == 0 && square == 0
}

// stripTrailingComment removes a trailing comment from a scalar value. A #
// starts a comment only outside quotes and only at the start of the value or
// after whitespace.
func stripTrailingComment(value string) string {
	inSingle, inDouble := false, false
	for i := 0; i < len(value); i++ {
		c := value[i]
		switch {
		case inSingle:
			if c == '\'' {
				inSingle = false
			}
		case inDouble:
			if c == '\\' {
				i++
			} else if c == '"' {
				inDouble = false
			}
		case c == '\'':
			inSingle = true
		case c == '"':
			inDouble = true
		case c == '#' && (i == 0 || value[i-1] == ' ' || value[i-1] == '\t'):
			return strings.TrimSpace(value[:i])
		}
	}
	return value
}

// parseDocument reads the top-level mapping and extracts the services block.
func (p *driftParser) parseDocument() ([]expectedService, error) {
	var services []expectedService
	sawServices := false
	for !p.done() {
		l, _ := p.cur()
		if l.indent != 0 {
			return nil, fmt.Errorf("%w: unexpected indent at %q", errDriftIndeterminate, l.text)
		}
		key, value, err := parseKeyLine(l)
		if err != nil {
			return nil, err
		}
		p.i++
		switch key {
		case "services":
			if value != "" || sawServices {
				return nil, fmt.Errorf("%w: services key", errDriftIndeterminate)
			}
			services, err = p.parseServices()
			if err != nil {
				return nil, err
			}
			sawServices = true
		default:
			p.skipSubtree(0)
		}
	}
	if !sawServices {
		return nil, fmt.Errorf("%w: no services key", errDriftIndeterminate)
	}
	if len(services) == 0 {
		return nil, fmt.Errorf("%w: no services declared", errDriftIndeterminate)
	}
	return services, nil
}

// parseServices reads the service bodies under a top-level services key. The
// cursor sits on the first line after the key.
func (p *driftParser) parseServices() ([]expectedService, error) {
	l, ok := p.cur()
	if !ok || l.indent == 0 {
		return nil, fmt.Errorf("%w: empty services block", errDriftIndeterminate)
	}
	serviceIndent := l.indent
	var services []expectedService
	for !p.done() {
		l, _ = p.cur()
		if l.indent < serviceIndent {
			break
		}
		if l.indent > serviceIndent {
			return nil, fmt.Errorf("%w: inconsistent service indent at %q", errDriftIndeterminate, l.text)
		}
		name, value, err := parseKeyLine(l)
		if err != nil {
			return nil, err
		}
		p.i++
		if value != "" {
			return nil, fmt.Errorf("%w: service %q body is not a block", errDriftIndeterminate, name)
		}
		next, ok := p.cur()
		if !ok || next.indent <= serviceIndent {
			return nil, fmt.Errorf("%w: service %q has no body", errDriftIndeterminate, name)
		}
		svc, err := p.parseServiceBody(name, serviceIndent)
		if err != nil {
			return nil, err
		}
		services = append(services, svc)
	}
	return services, nil
}

// parseServiceBody reads one service body. Every body key sits at the body
// indent; nested content belongs to the key handler that follows it.
func (p *driftParser) parseServiceBody(name string, serviceIndent int) (expectedService, error) {
	l, _ := p.cur()
	bodyIndent := l.indent
	var (
		profiles    []string
		replicas    int
		replicasSet bool
	)
	for !p.done() {
		l, _ = p.cur()
		if l.indent <= serviceIndent {
			break
		}
		if l.indent != bodyIndent {
			return expectedService{}, fmt.Errorf("%w: inconsistent body indent at %q", errDriftIndeterminate, l.text)
		}
		key, value, err := parseKeyLine(l)
		if err != nil {
			return expectedService{}, err
		}
		p.i++
		switch key {
		case "profiles":
			profiles, err = p.parseProfiles(value, bodyIndent)
			if err != nil {
				return expectedService{}, err
			}
		case "deploy":
			if value != "" || replicasSet {
				return expectedService{}, fmt.Errorf("%w: deploy key", errDriftIndeterminate)
			}
			replicas, replicasSet, err = p.parseDeployReplicas(bodyIndent)
			if err != nil {
				return expectedService{}, err
			}
		default:
			p.skipSubtree(bodyIndent)
		}
	}
	if len(profiles) > 0 {
		// Which profiles are enabled on the target depends on the Compose
		// environment (for example COMPOSE_PROFILES in the app directory),
		// which the middleware does not expose through the API. Judging a
		// profiled service would guess, so the whole document is skipped.
		return expectedService{}, fmt.Errorf("%w: service %q declares profiles", errDriftIndeterminate, name)
	}
	count := 1
	if replicasSet {
		count = replicas
	}
	return expectedService{name: name, replicas: count}, nil
}

// parseProfiles reads a profiles value: either a block sequence under the key
// or a flow sequence on the key line. Only plain or simply quoted scalars are
// accepted as profile names.
func (p *driftParser) parseProfiles(value string, bodyIndent int) ([]string, error) {
	if value == "" {
		var items []string
		for !p.done() {
			l, _ := p.cur()
			if l.indent <= bodyIndent {
				break
			}
			item, ok := strings.CutPrefix(l.text, "- ")
			if !ok || strings.TrimSpace(item) == "" || strings.Contains(item, ": ") {
				return nil, fmt.Errorf("%w: profiles item %q", errDriftIndeterminate, l.text)
			}
			name, err := unquoteDriftScalar(strings.TrimSpace(item))
			if err != nil {
				return nil, err
			}
			items = append(items, name)
			p.i++
		}
		return items, nil
	}
	if !strings.HasPrefix(value, "[") || !strings.HasSuffix(value, "]") {
		return nil, fmt.Errorf("%w: profiles value %q", errDriftIndeterminate, value)
	}
	inner := strings.TrimSpace(value[1 : len(value)-1])
	if inner == "" {
		return nil, nil
	}
	if strings.ContainsAny(inner, "[]{}") {
		return nil, fmt.Errorf("%w: nested flow in profiles", errDriftIndeterminate)
	}
	var items []string
	for _, part := range strings.Split(inner, ",") {
		name, err := unquoteDriftScalar(strings.TrimSpace(part))
		if err != nil {
			return nil, err
		}
		if name == "" {
			return nil, fmt.Errorf("%w: empty profiles item", errDriftIndeterminate)
		}
		items = append(items, name)
	}
	return items, nil
}

// parseDeployReplicas reads the replicas count from a deploy mapping under the
// service body. Only a plain, positive integer is accepted; anything else is
// indeterminate. It reports whether the key was present at all.
func (p *driftParser) parseDeployReplicas(bodyIndent int) (int, bool, error) {
	l, ok := p.cur()
	if !ok || l.indent <= bodyIndent {
		return 0, false, nil
	}
	deployIndent := l.indent
	count, set := 0, false
	for !p.done() {
		l, _ = p.cur()
		if l.indent <= bodyIndent {
			break
		}
		if l.indent < deployIndent {
			return 0, false, fmt.Errorf("%w: inconsistent deploy indent at %q", errDriftIndeterminate, l.text)
		}
		if l.indent > deployIndent {
			return 0, false, fmt.Errorf("%w: nested deploy content at %q", errDriftIndeterminate, l.text)
		}
		key, value, err := parseKeyLine(l)
		if err != nil {
			return 0, false, err
		}
		p.i++
		if key == "replicas" {
			if set {
				return 0, false, fmt.Errorf("%w: duplicate deploy replicas", errDriftIndeterminate)
			}
			n, err := parseReplicaCount(value)
			if err != nil {
				return 0, false, err
			}
			count, set = n, true
			continue
		}
		p.skipSubtree(deployIndent)
	}
	return count, set, nil
}

// parseReplicaCount accepts a plain positive integer, optionally wrapped in a
// simple single- or double-quoted scalar with no escapes, because native Compose
// coerces a quoted digits string to the replicas count, so a deployment-time
// rendered replicas value stays drift-judgeable. A signed, fractional,
// expression, anchored, or escaped value is indeterminate rather than guessed.
func parseReplicaCount(value string) (int, error) {
	inner, err := unquoteDriftScalar(value)
	if err != nil {
		return 0, err
	}
	if inner == "" || strings.ContainsAny(inner, "+-eE. ") || !isAllDigits(inner) {
		return 0, fmt.Errorf("%w: replicas value %q", errDriftIndeterminate, value)
	}
	n, err := strconv.Atoi(inner)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("%w: replicas value %q", errDriftIndeterminate, value)
	}
	return n, nil
}

func isAllDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return len(s) > 0
}

// unquoteDriftScalar accepts a plain, single-quoted, or simply double-quoted
// scalar. Backslash escapes other than \" and \\ inside double quotes are
// refused rather than approximated.
func unquoteDriftScalar(s string) (string, error) {
	if len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'' {
		return strings.ReplaceAll(s[1:len(s)-1], "''", "'"), nil
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		inner := s[1 : len(s)-1]
		var b strings.Builder
		for i := 0; i < len(inner); i++ {
			if inner[i] == '\\' && i+1 < len(inner) && (inner[i+1] == '"' || inner[i+1] == '\\') {
				b.WriteByte(inner[i+1])
				i++
				continue
			}
			if inner[i] == '\\' {
				return "", fmt.Errorf("%w: escape in %q", errDriftIndeterminate, s)
			}
			b.WriteByte(inner[i])
		}
		return b.String(), nil
	}
	if strings.ContainsAny(s, "'\"") {
		return "", fmt.Errorf("%w: scalar %q", errDriftIndeterminate, s)
	}
	return s, nil
}

// runtimeDriftFindings compares the app's live containers with the expected
// services and returns one finding per discrepancy. A service whose container
// count differs from the declared count (missing, short, or surplus) and any
// crashed container are drift. Containers whose service name is not declared
// are ignored on purpose: Compose itself may add version-specific helper
// containers, and the --remove-orphans redeploy clears true orphans at the
// next legitimate apply, so counting them as drift would risk churn. An
// exited container is a one-shot service that completed, which is a normal
// state, not drift.
func runtimeDriftFindings(expected []expectedService, actual []truenas.ContainerInfo) []string {
	counts := make(map[string]int, len(expected))
	var findings []string
	for _, c := range actual {
		if c.State == truenas.ContainerStateCrashed {
			findings = append(findings, fmt.Sprintf("container %q for service %q is crashed", c.ID, c.ServiceName))
		}
		counts[c.ServiceName]++
	}
	for _, e := range expected {
		if counts[e.name] != e.replicas {
			findings = append(findings, fmt.Sprintf("service %q: expected %d container(s), found %d", e.name, e.replicas, counts[e.name]))
		}
	}
	return findings
}
