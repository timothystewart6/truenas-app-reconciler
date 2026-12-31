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

// Container states reported for each entry of an app's active workloads and
// app.container_ids, derived by the middleware from the Docker container
// state: a running container with a failing health check reports starting, a
// container that exited nonzero reports crashed, and a container that exited
// zero (a completed one-shot service) reports exited. See docs/contract.md.
const (
	ContainerStateCrashed  = "crashed"
	ContainerStateCreated  = "created"
	ContainerStateExited   = "exited"
	ContainerStateRunning  = "running"
	ContainerStateStarting = "starting"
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

// AppWorkloads groups an app's running containers as reported by the
// AppEntry active_workloads object. Only the container details the
// reconciler consumes are modeled; the other native fields (used_ports,
// volumes, images, networks) are ignored on decode.
type AppWorkloads struct {
	Containers       int             `json:"containers"`
	ContainerDetails []ContainerInfo `json:"container_details"`
}

// App is an app entry from app.query. Name is the app_name identity used by
// update, redeploy, start, and stop. The shape is modeled on the pinned
// TS-25.10.10 AppEntry, whose active_workloads is an object carrying
// container_details, not an array. See docs/contract.md.
type App struct {
	Name      string        `json:"name"`
	State     AppEntryState `json:"state"`
	Workloads AppWorkloads  `json:"active_workloads"`
}

// appQuerySelect narrows app.query projections to the native fields the
// client models, keeping responses far below the WebSocket message bound.
var appQuerySelect = []string{"name", "state", "active_workloads"}

// appPageSize bounds app.query pages so no single response approaches the
// WebSocket message limit; Apps loops pages to return the full set without
// silent truncation.
const appPageSize = 20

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

// FindAppByName returns the app entry with the given app_name using a
// server-side exact-name filter, so the lookup does not depend on the size
// of the full app list. It returns ErrNotFound when no app matches.
func (c *Client) FindAppByName(ctx context.Context, appName string) (*App, error) {
	filters := []any{[]any{"name", "=", appName}}
	apps, err := c.queryApps(ctx, filters, map[string]any{"select": appQuerySelect})
	if err != nil {
		return nil, err
	}
	if len(apps) == 1 {
		return &apps[0], nil
	}
	if len(apps) == 0 {
		return nil, fmt.Errorf("%w: app %q", ErrNotFound, appName)
	}
	return nil, fmt.Errorf("truenas: app.query for %q returned %d entries, want at most 1", appName, len(apps))
}

// queryApps runs app.query with the given filters and options. Both
// positional arguments are always sent (QueryArgs: filters, options) so an
// empty filter list is explicit rather than relying on positional defaults.
func (c *Client) queryApps(ctx context.Context, filters []any, options map[string]any) ([]App, error) {
	raw, err := c.app.call(ctx, "app.query", []any{filters, options})
	if err != nil {
		return nil, err
	}
	var apps []App
	if err := json.Unmarshal(raw, &apps); err != nil {
		return nil, fmt.Errorf("truenas: app.query: unexpected result shape: %w", err)
	}
	return apps, nil
}

// Apps returns all app entries, fetched in bounded pages via the supported
// offset/limit query options and assembled until exhausted, so no single
// response approaches the WebSocket message bound and nothing is silently
// truncated.
func (c *Client) Apps(ctx context.Context) ([]App, error) {
	var out []App
	for offset := 0; ; offset += appPageSize {
		options := map[string]any{
			"limit":  appPageSize,
			"offset": offset,
			"select": appQuerySelect,
		}
		page, err := c.queryApps(ctx, []any{}, options)
		if err != nil {
			return nil, err
		}
		out = append(out, page...)
		if len(page) < appPageSize {
			return out, nil
		}
	}
}

// AppConfig returns the full stored config dict for an app via app.config.
// For custom apps the middleware unwraps custom_compose_config at create time
// and stores the raw compose document, so the reply is that document verbatim
// with any include at the top level (source-verified against TS-25.10.10; see
// docs/contract.md).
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
		"custom_compose_config_string": composeConfigString,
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

// inventorySelect narrows the app.query projection for the batch inventory.
// It adds the native custom_app flag, which separates custom (managed) apps
// from catalog apps, and the config field carrying each app's registration
// configuration, retrieved through the supported query-options.extra.retrieve_config
// option (source-verified against TS-25.10.10; see docs/contract.md).
var inventorySelect = []string{"name", "state", "active_workloads", "custom_app", "config"}

// InventoryEntry is one app entry of the batch inventory: the app entry
// fields plus the native custom_app flag and the registration configuration
// retrieved via extra.retrieve_config. For custom apps the config is the
// stored Compose document verbatim, with any include at the top level, the
// same shape app.config returns. For catalog apps it is the catalog's
// current configuration. Config is nil when the middleware returned no
// config for the entry.
type InventoryEntry struct {
	Name      string         `json:"name"`
	State     AppEntryState  `json:"state"`
	Workloads AppWorkloads   `json:"active_workloads"`
	CustomApp bool           `json:"custom_app"`
	Config    map[string]any `json:"config,omitempty"`
}

// Inventory returns the full app inventory in bounded pages, like Apps, and
// additionally retrieves each app's registration configuration via the
// supported query-options.extra.retrieve_config option, so a batch caller
// can index managed names, states, custom-app status, workloads, and
// registration config in one paged scan instead of one app.config call per
// app.
//
// The inventory is only meaningful when the Docker service is RUNNING: the
// middleware's app.query returns an empty list when its Docker state
// validation fails (source-verified against TS-25.10.10), so an empty or
// short inventory from an unhealthy Docker service must never be read as
// missing apps. Callers check DockerStatus first and abort on an
// unreliable inventory or authentication failure rather than infer absence.
func (c *Client) Inventory(ctx context.Context) ([]InventoryEntry, error) {
	var out []InventoryEntry
	for offset := 0; ; offset += appPageSize {
		options := map[string]any{
			"limit":  appPageSize,
			"offset": offset,
			"select": inventorySelect,
			"extra":  map[string]any{"retrieve_config": true},
		}
		raw, err := c.app.call(ctx, "app.query", []any{[]any{}, options})
		if err != nil {
			return nil, err
		}
		var page []InventoryEntry
		if err := json.Unmarshal(raw, &page); err != nil {
			return nil, fmt.Errorf("truenas: app.query inventory: unexpected result shape: %w", err)
		}
		out = append(out, page...)
		if len(page) < appPageSize {
			return out, nil
		}
	}
}

// DockerStatus reports the Docker service state via docker.status, which
// returns {status, description} (see docs/contract.md). Batch callers
// require the RUNNING state before inferring that an app is missing from
// an inventory, because app.query answers an empty list when the
// middleware's Docker state validation fails. An error or any non-RUNNING
// state makes the inventory unreliable for absence inference.
func (c *Client) DockerStatus(ctx context.Context) (string, error) {
	raw, err := c.app.call(ctx, "docker.status", []any{})
	if err != nil {
		return "", err
	}
	var st struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return "", fmt.Errorf("truenas: docker.status: unexpected result shape: %w", err)
	}
	return st.Status, nil
}
