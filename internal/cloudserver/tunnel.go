package cloudserver

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/gorilla/websocket"

	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/tunnel"
)

const (
	defaultTunnelRecheck = 60 * time.Second
	tunnelRecheckTimeout = 10 * time.Second
)

// OpenCabFile streams a file, or a byte range of it, from a cab connected to this instance.
// Callers must authorize the user for the cab first. See tunnel.Hub.OpenFile for semantics.
func (s *Server) OpenCabFile(ctx context.Context, cabID, root, name string, offset, length int64) (*tunnel.File, error) {
	return s.tunnels.OpenFile(ctx, cabID, root, name, offset, length)
}

// CloseTunnels drops all cab tunnels so daemons reconnect to another instance. Use at shutdown:
// http.Server.Shutdown does not close upgraded connections.
func (s *Server) CloseTunnels() { s.tunnels.Close() }

func (s *Server) handleDaemonTunnel(w http.ResponseWriter, r *http.Request) {
	cab, ok := s.authenticateDaemon(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Invalid cab token."})
		return
	}
	if !cab.TunnelEnabled {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "The tunnel is turned off for this cab."})
		return
	}
	upgrader := websocket.Upgrader{HandshakeTimeout: 10 * time.Second}
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		s.cfg.Logger.Warn("Cab tunnel upgrade failed", "cab_id", cab.ID, "err", err)
		return
	}
	session, err := s.tunnels.Attach(cab.ID, ws)
	if err != nil {
		s.cfg.Logger.Warn("Cab tunnel failed to start", "cab_id", cab.ID, "err", err)
		return
	}
	defer session.Close()
	s.cfg.Logger.Info("Cab tunnel connected", "cab_id", cab.ID)

	// The first check closes the gap between authenticating and attaching. Later ones catch
	// changes made through another instance or by deleting the arcade.
	ticker := time.NewTicker(s.cfg.TunnelRecheck)
	defer ticker.Stop()
	for s.tunnelAllowed(r.Context(), cab) {
		select {
		case <-session.Done():
			s.cfg.Logger.Info("Cab tunnel disconnected", "cab_id", cab.ID)
			return
		case <-ticker.C:
		}
	}
	s.cfg.Logger.Info("Cab tunnel dropped: token revoked or tunnel turned off", "cab_id", cab.ID)
}

// tunnelAllowed rechecks the cab's token and tunnel switch. Store failures count as allowed so an
// outage does not drop working tunnels.
func (s *Server) tunnelAllowed(ctx context.Context, cab cloudstore.Cab) bool {
	ctx, cancel := context.WithTimeout(ctx, tunnelRecheckTimeout)
	defer cancel()
	current, err := s.store.GetCabByTokenHash(ctx, cab.DaemonTokenHash)
	if errors.Is(err, cloudstore.ErrNotFound) {
		return false
	}
	if err != nil {
		s.cfg.Logger.Warn("Cab tunnel recheck failed", "cab_id", cab.ID, "err", err)
		return true
	}
	return current.ID == cab.ID && current.TunnelEnabled
}
