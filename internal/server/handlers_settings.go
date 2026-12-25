package server

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os/exec"
	"strings"
	"time"

	"split-vpn-webui/internal/prewarm"
	"split-vpn-webui/internal/settings"
	"split-vpn-webui/internal/util"
)

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	current, err := s.settings.Get()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	interfaces, err := util.InterfacesWithAddrs()
	if err != nil {
		interfaces = nil
	}
	// Scrub auth fields — never expose hash or token via settings API.
	safe := settings.Settings{
		FlowRuleTracking:               current.FlowRuleTracking,
		ListenInterface:                current.ListenInterface,
		WANInterface:                   current.WANInterface,
		PrewarmParallelism:             current.PrewarmParallelism,
		PrewarmDoHTimeoutSeconds:       current.PrewarmDoHTimeoutSeconds,
		PrewarmQueryAttempts:           current.PrewarmQueryAttempts,
		PrewarmIntervalSeconds:         current.PrewarmIntervalSeconds,
		PrewarmExtraNameservers:        current.PrewarmExtraNameservers,
		PrewarmECSProfiles:             current.PrewarmECSProfiles,
		ResolverParallelism:            current.ResolverParallelism,
		ResolverTimeoutSeconds:         current.ResolverTimeoutSeconds,
		ResolverIntervalSeconds:        current.ResolverIntervalSeconds,
		ResolverDomainTimeoutSeconds:   current.ResolverDomainTimeoutSeconds,
		ResolverASNTimeoutSeconds:      current.ResolverASNTimeoutSeconds,
		ResolverWildcardTimeoutSeconds: current.ResolverWildcardTimeoutSeconds,
		ResolverDomainEnabled:          current.ResolverDomainEnabled,
		ResolverASNEnabled:             current.ResolverASNEnabled,
		ResolverWildcardEnabled:        current.ResolverWildcardEnabled,
		DebugLogEnabled:                current.DebugLogEnabled,
		DebugLogLevel:                  current.DebugLogLevel,
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"settings":   safe,
		"interfaces": interfaces,
	})
}

func (s *Server) handleSaveSettings(w http.ResponseWriter, r *http.Request) {
	// Decode only the public, user-editable fields.
	type SettingsForm struct {
		ListenInterface                string `json:"listenInterface"`
		WANInterface                   string `json:"wanInterface"`
		PrewarmParallelism             int    `json:"prewarmParallelism"`
		PrewarmDoHTimeoutSeconds       int    `json:"prewarmDoHTimeoutSeconds"`
		PrewarmQueryAttempts           int    `json:"prewarmQueryAttempts"`
		PrewarmIntervalSeconds         int    `json:"prewarmIntervalSeconds"`
		PrewarmExtraNameservers        string `json:"prewarmExtraNameservers"`
		PrewarmECSProfiles             string `json:"prewarmEcsProfiles"`
		ResolverParallelism            int    `json:"resolverParallelism"`
		ResolverTimeoutSeconds         int    `json:"resolverTimeoutSeconds"`
		ResolverIntervalSeconds        int    `json:"resolverIntervalSeconds"`
		ResolverDomainTimeoutSeconds   int    `json:"resolverDomainTimeoutSeconds"`
		ResolverASNTimeoutSeconds      int    `json:"resolverAsnTimeoutSeconds"`
		ResolverWildcardTimeoutSeconds int    `json:"resolverWildcardTimeoutSeconds"`
		ResolverDomainEnabled          *bool  `json:"resolverDomainEnabled"`
		ResolverASNEnabled             *bool  `json:"resolverAsnEnabled"`
		ResolverWildcardEnabled        *bool  `json:"resolverWildcardEnabled"`
		DebugLogEnabled                *bool  `json:"debugLogEnabled"`
		DebugLogLevel                  string `json:"debugLogLevel"`
	}
	// The existing settings forms send all their fields. A tracking-only
	// request must not reset any of those values or schedule a restart.
	var payload struct {
		*SettingsForm
		FlowRuleTracking json.RawMessage `json:"flowRuleTracking"`
	}
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(&payload); err != nil || decoder.Decode(new(any)) != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}
	if payload.SettingsForm == nil && payload.FlowRuleTracking == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "no settings supplied"})
		return
	}
	if payload.FlowRuleTracking != nil && string(payload.FlowRuleTracking) != "true" && string(payload.FlowRuleTracking) != "false" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "flowRuleTracking must be a boolean"})
		return
	}
	if payload.SettingsForm != nil {
		payload.PrewarmExtraNameservers = prewarm.NormalizeMultilineSetting(payload.PrewarmExtraNameservers)
		payload.PrewarmECSProfiles = prewarm.NormalizeMultilineSetting(payload.PrewarmECSProfiles)
		if _, err := prewarm.ParseNameserverLines(payload.PrewarmExtraNameservers); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if _, err := prewarm.ParseECSProfiles(payload.PrewarmECSProfiles); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
	}
	changed := false
	updated, err := s.settings.Update(func(updated *settings.Settings) {
		if payload.FlowRuleTracking != nil {
			updated.FlowRuleTracking = string(payload.FlowRuleTracking) == "true"
		}
		if payload.SettingsForm == nil {
			return
		}
		changed = updated.ListenInterface != payload.ListenInterface || updated.WANInterface != payload.WANInterface
		updated.ListenInterface = payload.ListenInterface
		updated.WANInterface = payload.WANInterface
		updated.PrewarmParallelism = payload.PrewarmParallelism
		updated.PrewarmDoHTimeoutSeconds = payload.PrewarmDoHTimeoutSeconds
		updated.PrewarmQueryAttempts = payload.PrewarmQueryAttempts
		updated.PrewarmIntervalSeconds = payload.PrewarmIntervalSeconds
		updated.PrewarmExtraNameservers = payload.PrewarmExtraNameservers
		updated.PrewarmECSProfiles = payload.PrewarmECSProfiles
		updated.ResolverParallelism = payload.ResolverParallelism
		updated.ResolverTimeoutSeconds = payload.ResolverTimeoutSeconds
		updated.ResolverIntervalSeconds = payload.ResolverIntervalSeconds
		updated.ResolverDomainTimeoutSeconds = payload.ResolverDomainTimeoutSeconds
		updated.ResolverASNTimeoutSeconds = payload.ResolverASNTimeoutSeconds
		updated.ResolverWildcardTimeoutSeconds = payload.ResolverWildcardTimeoutSeconds
		updated.ResolverDomainEnabled = payload.ResolverDomainEnabled
		updated.ResolverASNEnabled = payload.ResolverASNEnabled
		updated.ResolverWildcardEnabled = payload.ResolverWildcardEnabled
		if payload.DebugLogEnabled != nil {
			updated.DebugLogEnabled = payload.DebugLogEnabled
		}
		if payload.DebugLogLevel != "" {
			updated.DebugLogLevel = strings.ToLower(strings.TrimSpace(payload.DebugLogLevel))
		}
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	// All preferences are already durable. A pending detach must not block
	// unrelated changes, even if the user retries with the very same form.
	var applyErrors []string
	if payload.FlowRuleTracking != nil {
		if err := s.syncFlowRuleTracking(); err != nil {
			log.Printf("flow rule tracking sync failed: %v", err)
			applyErrors = append(applyErrors, "rule tracking cleanup is pending")
		}
	}
	if payload.SettingsForm != nil {
		if s.diagLog != nil {
			enabled := updated.DebugLogEnabled != nil && *updated.DebugLogEnabled
			if err := s.diagLog.Configure(enabled, updated.DebugLogLevel); err != nil {
				log.Printf("diagnostics logging configure warning: %v", err)
			}
		}
		if err := s.refreshState(); err != nil {
			applyErrors = append(applyErrors, "state refresh failed: "+err.Error())
		} else {
			s.broadcastUpdate(nil)
		}
	}
	if len(applyErrors) != 0 {
		message := "Settings saved, but " + strings.Join(applyErrors, "; ") + ". Retry Save Settings."
		// Don't interrupt a pending detach. A retry won't detect an interface
		// change because the new values are already on disk.
		if changed {
			message += " Restart the service manually after the retry succeeds to apply the interface changes."
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": message})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})

	if s.systemdManaged && changed {
		s.scheduleRestart()
	}
}

func (s *Server) handleSystemRestart(w http.ResponseWriter, r *http.Request) {
	if !s.systemdManaged {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "restart is only available when running under systemd"})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "restarting"})
	s.scheduleRestart()
}

func (s *Server) scheduleRestart() {
	go func() {
		time.Sleep(500 * time.Millisecond)
		cmd := exec.Command("systemctl", "restart", "split-vpn-webui.service")
		if err := cmd.Run(); err != nil {
			log.Printf("systemd restart failed: %v", err)
			return
		}
		log.Printf("requested systemd restart of split-vpn-webui.service")
	}()
}
