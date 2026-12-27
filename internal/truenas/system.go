package truenas

import (
	"context"
	"encoding/json"
	"fmt"
)

// Version returns the TrueNAS server version string, for example
// "TrueNAS-25.10.1", via system.version. It requires authentication and
// confirms reachability and a valid API key.
func (c *Client) Version(ctx context.Context) (string, error) {
	raw, err := c.app.call(ctx, "system.version", []any{})
	if err != nil {
		return "", err
	}
	var v string
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", fmt.Errorf("truenas: system.version: unexpected result shape: %w", err)
	}
	return v, nil
}

// Ping returns the server pong via core.ping. Unauthenticated connections may
// also answer, so it is a reachability probe that does not validate the API
// key.
func (c *Client) Ping(ctx context.Context) (string, error) {
	raw, err := c.app.call(ctx, "core.ping", []any{})
	if err != nil {
		return "", err
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", fmt.Errorf("truenas: core.ping: unexpected result shape: %w", err)
	}
	return s, nil
}
