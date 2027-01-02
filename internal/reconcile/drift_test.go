package reconcile

import (
	"errors"
	"strings"
	"testing"

	"github.com/timothystewart6/truenas-app-reconciler/internal/interp"
	"github.com/timothystewart6/truenas-app-reconciler/internal/truenas"
)

func requireIndeterminate(t *testing.T, doc string) {
	t.Helper()
	_, err := parseExpectedServices([]byte(doc))
	if !errors.Is(err, errDriftIndeterminate) {
		t.Errorf("parseExpectedServices(%q) error = %v, want errDriftIndeterminate", doc, err)
	}
}

func TestParseExpectedServicesBasic(t *testing.T) {
	doc := "services:\n  web:\n    image: nginx:alpine\n  db:\n    image: postgres:17\n    deploy:\n      replicas: 3\n"
	got, err := parseExpectedServices([]byte(doc))
	if err != nil {
		t.Fatalf("parseExpectedServices: %v", err)
	}
	want := []expectedService{{name: "web", replicas: 1}, {name: "db", replicas: 3}}
	if len(got) != len(want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("service %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestParseExpectedServicesSkipsUnconsumedStructure(t *testing.T) {
	doc := `version: "3"
volumes:
  data:
    driver: local
networks:
  front: {}
services:
  web:
    image: nginx:alpine # trailing comment
    command: sh -c 'sleep 3600'
    environment:
      - FOO=bar
      - BAZ=qux
    healthcheck:
      test: ["CMD", "curl", "-f", "http://localhost"]
      interval: 30s
    deploy:
      replicas: 2
      update_config:
        parallelism: 1
      resources:
        limits:
          memory: 1g
  jobs:
    image: alpine:latest
    command: |
      echo replicas: 99
      echo profiles: [nope]
      echo hello
`
	got, err := parseExpectedServices([]byte(doc))
	if err != nil {
		t.Fatalf("parseExpectedServices: %v", err)
	}
	want := []expectedService{{name: "web", replicas: 2}, {name: "jobs", replicas: 1}}
	if len(got) != len(want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("service %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestParseExpectedServicesProfilesFlowAndQuoted(t *testing.T) {
	// A document whose only profiled service is refused; a document with a
	// flow profiles list on a service is also refused because any declared
	// profile makes the enabled set unknowable.
	requireIndeterminate(t, "services:\n  web:\n    image: nginx\n    profiles: [debug]\n")
	requireIndeterminate(t, "services:\n  web:\n    image: nginx\n    profiles:\n      - debug\n      - tools\n")
	requireIndeterminate(t, "services:\n  web:\n    image: nginx\n    profiles: [\"de bug\"]\n")
}

func TestParseExpectedServicesCRLF(t *testing.T) {
	doc := "services:\r\n  web:\r\n    image: nginx:alpine\r\n"
	got, err := parseExpectedServices([]byte(doc))
	if err != nil {
		t.Fatalf("parseExpectedServices: %v", err)
	}
	if len(got) != 1 || got[0].name != "web" || got[0].replicas != 1 {
		t.Errorf("got %+v, want one web service", got)
	}
}

func TestParseExpectedServicesIndeterminate(t *testing.T) {
	cases := map[string]string{
		"no services key":             "volumes:\n  data:\n",
		"empty services block":        "services:\n",
		"service without body":        "services:\n  web:\n",
		"flow services mapping":       "services: {web: {image: nginx}}\n",
		"anchor definition+alias":     "x-base: &base\n  image: nginx\nservices:\n  web:\n    <<: *base\n",
		"alias value":                 "x-base: image\nservices:\n  web:\n    image: *x-base\n",
		"merge key":                   "services:\n  web:\n    <<: base\n    image: nginx\n",
		"tag value":                   "services:\n  web:\n    image: !reference nginx\n",
		"tab indentation":             "services:\n\tweb:\n\t  image: nginx\n",
		"document marker":             "---\nservices:\n  web:\n    image: nginx\n---\n",
		"quoted non-numeric replicas": "services:\n  web:\n    image: nginx\n    deploy:\n      replicas: \"two\"\n",
		"quoted padded replicas":      "services:\n  web:\n    image: nginx\n    deploy:\n      replicas: \" 2\"\n",
		"zero replicas":               "services:\n  web:\n    image: nginx\n    deploy:\n      replicas: 0\n",
		"negative replicas":           "services:\n  web:\n    image: nginx\n    deploy:\n      replicas: -1\n",
		"expression replicas":         "services:\n  web:\n    image: nginx\n    deploy:\n      replicas: 1+1\n",
		"unbalanced flow":             "services:\n  web:\n    image: nginx\n    environment: {\n",
		"unterminated quote":          "services:\n  web:\n    image: 'nginx\n",
		"block scalar replicas":       "services:\n  web:\n    image: nginx\n    deploy:\n      replicas: |\n        2\n",
		"flow deploy":                 "services:\n  web:\n    image: nginx\n    deploy: {replicas: 2}\n",
		"profiles block scalar":       "services:\n  web:\n    image: nginx\n    profiles: |\n      debug\n",
		"non-map line":                "services:\n  web:\n    image: nginx\n  just-a-scalar\n",
		"service body inline":         "services:\n  web: {image: nginx}\n",
		"profiles mapping item":       "services:\n  web:\n    image: nginx\n    profiles:\n      - name: debug\n",
	}
	for name, doc := range cases {
		t.Run(name, func(t *testing.T) { requireIndeterminate(t, doc) })
	}
}

// TestParseExpectedServicesQuotedReplicas covers the drift side of the
// deployment-time rendering boundary: a rendered replicas value stays a quoted
// digits string, and native Compose coerces that string to the replicas count,
// so the drift detector must judge the app instead of skipping the whole
// runtime check.
func TestParseExpectedServicesQuotedReplicas(t *testing.T) {
	for _, value := range []string{`"2"`, `'2'`} {
		doc := "services:\n  web:\n    image: nginx\n    deploy:\n      replicas: " + value + "\n"
		got, err := parseExpectedServices([]byte(doc))
		if err != nil {
			t.Fatalf("parseExpectedServices(%q): %v", doc, err)
		}
		if len(got) != 1 || got[0].name != "web" || got[0].replicas != 2 {
			t.Errorf("parseExpectedServices(%q) = %+v, want one web service with 2 replicas", doc, got)
		}
	}
}

// TestRenderedReplicasRemainDriftJudgeable ties the deployment-time rendering
// boundary to the drift detector: a document whose replicas count comes from a
// supplied variable renders to a quoted digits string, and the rendered bytes
// must still produce a judged expected set instead of an indeterminate skip.
func TestRenderedReplicasRemainDriftJudgeable(t *testing.T) {
	doc := "services:\n  web:\n    image: nginx\n    deploy:\n      replicas: ${REPLICAS}\n"
	res, err := interp.Render([]byte(doc), map[string]string{"REPLICAS": "3"}, nil)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	got, err := parseExpectedServices(res.Rendered)
	if err != nil {
		t.Fatalf("parseExpectedServices(%q): %v", res.Rendered, err)
	}
	if len(got) != 1 || got[0].name != "web" || got[0].replicas != 3 {
		t.Errorf("parseExpectedServices(%q) = %+v, want one web service with 3 replicas", res.Rendered, got)
	}
}

func TestRuntimeDriftFindings(t *testing.T) {
	expected := []expectedService{{name: "web", replicas: 2}, {name: "jobs", replicas: 1}}

	t.Run("converged with a completed one-shot", func(t *testing.T) {
		actual := []truenas.ContainerInfo{
			{ID: "a", ServiceName: "web", State: truenas.ContainerStateRunning},
			{ID: "b", ServiceName: "web", State: truenas.ContainerStateRunning},
			{ID: "c", ServiceName: "jobs", State: truenas.ContainerStateExited},
		}
		if findings := runtimeDriftFindings(expected, actual); len(findings) != 0 {
			t.Errorf("findings = %v, want none", findings)
		}
	})

	t.Run("missing replica", func(t *testing.T) {
		actual := []truenas.ContainerInfo{
			{ID: "a", ServiceName: "web", State: truenas.ContainerStateRunning},
			{ID: "c", ServiceName: "jobs", State: truenas.ContainerStateExited},
		}
		findings := runtimeDriftFindings(expected, actual)
		if len(findings) != 1 || !strings.Contains(findings[0], `service "web"`) {
			t.Errorf("findings = %v, want one web shortfall", findings)
		}
	})

	t.Run("missing service", func(t *testing.T) {
		actual := []truenas.ContainerInfo{
			{ID: "a", ServiceName: "web", State: truenas.ContainerStateRunning},
			{ID: "b", ServiceName: "web", State: truenas.ContainerStateRunning},
		}
		findings := runtimeDriftFindings(expected, actual)
		if len(findings) != 1 || !strings.Contains(findings[0], `service "jobs"`) {
			t.Errorf("findings = %v, want one jobs shortfall", findings)
		}
	})

	t.Run("crashed container", func(t *testing.T) {
		actual := []truenas.ContainerInfo{
			{ID: "a", ServiceName: "web", State: truenas.ContainerStateRunning},
			{ID: "b", ServiceName: "web", State: truenas.ContainerStateRunning},
			{ID: "c", ServiceName: "jobs", State: truenas.ContainerStateCrashed},
		}
		findings := runtimeDriftFindings(expected, actual)
		if len(findings) != 1 || !strings.Contains(findings[0], "crashed") {
			t.Errorf("findings = %v, want one crashed finding", findings)
		}
	})

	t.Run("surplus replica", func(t *testing.T) {
		actual := []truenas.ContainerInfo{
			{ID: "a", ServiceName: "web", State: truenas.ContainerStateRunning},
			{ID: "b", ServiceName: "web", State: truenas.ContainerStateRunning},
			{ID: "d", ServiceName: "web", State: truenas.ContainerStateRunning},
			{ID: "c", ServiceName: "jobs", State: truenas.ContainerStateExited},
		}
		findings := runtimeDriftFindings(expected, actual)
		if len(findings) != 1 || !strings.Contains(findings[0], `service "web"`) {
			t.Errorf("findings = %v, want one web surplus", findings)
		}
	})

	t.Run("undeclared containers are ignored", func(t *testing.T) {
		actual := []truenas.ContainerInfo{
			{ID: "a", ServiceName: "web", State: truenas.ContainerStateRunning},
			{ID: "b", ServiceName: "web", State: truenas.ContainerStateRunning},
			{ID: "c", ServiceName: "jobs", State: truenas.ContainerStateExited},
			{ID: "e", ServiceName: "ghost", State: truenas.ContainerStateRunning},
		}
		if findings := runtimeDriftFindings(expected, actual); len(findings) != 0 {
			t.Errorf("findings = %v, want none", findings)
		}
	})
}
