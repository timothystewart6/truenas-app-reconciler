// Package truenas is a minimal client for the TrueNAS SCALE middleware API
// used by the app reconciler.
//
// The client speaks the versioned JSON-RPC WebSocket API exposed by TrueNAS
// SCALE 25.10 and covers only the operations the reconciler needs: probing
// system reachability, inspecting and managing custom apps, transferring
// compose files, and waiting for jobs to finish.
//
// Credentials are injected by the caller and never logged. TLS verification
// is enabled by default for both HTTPS and WSS connections.
package truenas
