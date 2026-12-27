package truenas

import (
	"context"
	"encoding/json"
	"fmt"
)

// AppEntryState is the lifecycle state of an app as reported by app.query.
type AppEntryState string

// App entry states reported by the middleware.
const (
	AppStateCrashed   AppEntryState = "CRASHED"
	AppStateDeploying AppEntryState = "DEPLOYING"
	AppStateRunning   AppEntryState = "RUNNING"
	AppStateStopped   AppEntryState = "STOPPED"
	AppStateStopping  AppEntryState = "STOPPING"
)

// ContainerInfo is per-container state exposed by the app entry's
// active_workloads[].container_details. Only native TrueNAS fields are
// exposed; per-container health is not part of the 25.10 API.
type ContainerInfo struct {
	ID          string `json:"id"`
	ServiceName string `json:"service_name"`
	Image       string `json:"image"`
	State       string `json:"state"` // crashed, created, exited, running, starting
}

// ActiveWorkload groups the containers of one app workload.
type ActiveWorkload struct {
	Containers []ContainerInfo `json:"container_details"`
}

// App is an app entry from app.query. Name is the app_name identity used by
// update, redeploy, start, and stop. The exact AppEntry field names are
// source-informed and pending live verification; see docs/contract.md.
type App struct {
	Name      string           `json:"name"`
	State     AppEntryState    `json:"state"`
	Workloads []ActiveWorkload `json:"active_workloads"`
}

// Containers returns the per-container state of an app, including
// non-running containers (crashed, created, exited, starting) by passing
// alive_only=false. It returns ErrNotFound when no app has the given name.
func (c *Client) Containers(ctx context.Context, appName string) ([]ContainerInfo, error) {
	ids, err := c.ContainerIDs(ctx, appName, false)
	if err != nil {
		return nil, err
	}
	out := make([]ContainerInfo, 0, len(ids))
	for _, info := range ids {
		out = append(out, info)
	}
	return out, nil
}

// FindAppByName returns the app entry with the given app_name. It returns
// ErrNotFound when no app matches.
func (c *Client) FindAppByName(ctx context.Context, appName string) (*App, error) {
	apps, err := c.Apps(ctx)
	if err != nil {
		return nil, err
	}
	for i := range apps {
		if apps[i].Name == appName {
			return &apps[i], nil
		}
	}
	return nil, fmt.Errorf("%w: app %q", ErrNotFound, appName)
}

// Apps returns all app entries. The middleware supports filtered queries,
// but the filter syntax is not yet verified, so matching is done
// client-side.
func (c *Client) Apps(ctx context.Context) ([]App, error) {
	raw, err := c.app.call(ctx, "app.query", []any{})
	if err != nil {
		return nil, err
	}
	var apps []App
	if err := json.Unmarshal(raw, &apps); err != nil {
		return nil, fmt.Errorf("truenas: app.query: unexpected result shape: %w", err)
	}
	return apps, nil
}

// AppConfig returns the full stored config dict for an app via app.config.
func (c *Client) AppConfig(ctx context.Context, appName string) (map[string]any, error) {
	raw, err := c.app.call(ctx, "app.config", []any{appName})
	if err != nil {
		return nil, err
	}
	var cfg map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("truenas: app.config: unexpected result shape: %w", err)
	}
	return cfg, nil
}

// ContainerIDs returns the app's Docker containers via app.container_ids,
// keyed by Docker container ID. The middleware defaults alive_only to true,
// returning only RUNNING containers; pass false for drift detection so
// crashed, created, exited, and starting containers are included. Identity
// is the Docker container ID string, not the app name.
func (c *Client) ContainerIDs(ctx context.Context, appName string, aliveOnly bool) (map[string]ContainerInfo, error) {
	raw, err := c.app.call(ctx, "app.container_ids", []any{appName, map[string]any{"alive_only": aliveOnly}})
	if err != nil {
		return nil, err
	}
	var ids map[string]ContainerInfo
	if err := json.Unmarshal(raw, &ids); err != nil {
		return nil, fmt.Errorf("truenas: app.container_ids: unexpected result shape: %w", err)
	}
	return ids, nil
}

// CreateAppRequest describes a custom app creation. ComposeConfigString and
// ComposeConfig are mutually exclusive; exactly one must be set. Include is
// an optional list of absolute dataset paths referenced by the compose
// config. Whether redeploy re-reads external include files is pending live
// verification; see docs/contract.md.
type CreateAppRequest struct {
	Name                string
	ComposeConfigString string
	ComposeConfig       map[string]any
	Include             []string
	Train               string // defaults to "stable"
	Version             string // defaults to "latest"
}

// CreateApp creates a custom app and returns the job that performs the
// deploy. It requires APPS_WRITE.
func (c *Client) CreateApp(ctx context.Context, req CreateAppRequest) (JobHandle, error) {
	if req.Name == "" {
		return JobHandle{}, fmt.Errorf("truenas: app name is required")
	}
	stringSet := req.ComposeConfigString != ""
	configSet := req.ComposeConfig != nil
	if stringSet == configSet {
		return JobHandle{}, fmt.Errorf("truenas: set exactly one of ComposeConfigString or ComposeConfig")
	}

	payload := map[string]any{
		"custom_app": true,
		"app_name":   req.Name,
	}
	if req.ComposeConfigString != "" {
		payload["custom_compose_config_string"] = req.ComposeConfigString
	} else {
		cfg := req.ComposeConfig
		if len(req.Include) > 0 {
			merged := make(map[string]any, len(cfg)+1)
			for k, v := range cfg {
				merged[k] = v
			}
			merged["include"] = req.Include
			cfg = merged
		}
		payload["custom_compose_config"] = cfg
	}
	train := req.Train
	if train == "" {
		train = "stable"
	}
	version := req.Version
	if version == "" {
		version = "latest"
	}
	payload["train"] = train
	payload["version"] = version

	raw, err := c.app.call(ctx, "app.create", []any{payload})
	if err != nil {
		return JobHandle{}, err
	}
	return decodeJobHandle(raw, jobOwnerApp)
}

// UpdateApp updates an app's config via app.update and returns the deploy
// job. On a running app the update effectively redeploys (compose up
// --force-recreate --remove-orphans); on a STOPPED app the config changes
// without redeploying.
func (c *Client) UpdateApp(ctx context.Context, appName string, composeConfigString string) (JobHandle, error) {
	payload := map[string]any{
		"update": map[string]any{
			"custom_compose_config_string": composeConfigString,
		},
	}
	raw, err := c.app.call(ctx, "app.update", []any{appName, payload})
	if err != nil {
		return JobHandle{}, err
	}
	return decodeJobHandle(raw, jobOwnerApp)
}

// RedeployApp re-renders the stored config and redeploys the app. It takes
// the string app_name, not a job id, and does not accept a new config; use
// UpdateApp for config changes.
func (c *Client) RedeployApp(ctx context.Context, appName string) (JobHandle, error) {
	raw, err := c.app.call(ctx, "app.redeploy", []any{appName})
	if err != nil {
		return JobHandle{}, err
	}
	return decodeJobHandle(raw, jobOwnerApp)
}

// StartApp starts a stopped app and returns the job.
func (c *Client) StartApp(ctx context.Context, appName string) (JobHandle, error) {
	raw, err := c.app.call(ctx, "app.start", []any{appName})
	if err != nil {
		return JobHandle{}, err
	}
	return decodeJobHandle(raw, jobOwnerApp)
}

// StopApp stops a running app and returns the job.
func (c *Client) StopApp(ctx context.Context, appName string) (JobHandle, error) {
	raw, err := c.app.call(ctx, "app.stop", []any{appName})
	if err != nil {
		return JobHandle{}, err
	}
	return decodeJobHandle(raw, jobOwnerApp)
}
