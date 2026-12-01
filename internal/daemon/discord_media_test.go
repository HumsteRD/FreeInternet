package daemon

import (
	"testing"

	"fi/internal/probe"
)

// Замирание картинок Discord — важный сбой: он должен входить в периодическую проверку,
// не считаться второстепенным и запускать переподбор после подтверждения.
func TestDiscordMediaFreezeTriggersSelect(t *testing.T) {
	var healthy, frozen []probe.Result
	found := false
	for _, target := range checkTargets(nil, false) {
		healthy = append(healthy, probe.Result{Target: target, Status: probe.OK})
		status := probe.OK
		if target.Host == "media.discordapp.net" {
			status, found = probe.Freeze16K, true
		}
		frozen = append(frozen, probe.Result{Target: target, Status: status})
	}
	if !found {
		t.Fatal("картинки Discord (media.discordapp.net) не входят в периодическую проверку")
	}
	failures := recoveryTargets(frozen)
	if len(failures) != 1 || failures[0].Host != "media.discordapp.net" || failures[0].Weight < 2 {
		t.Fatalf("Discord media freeze should be a primary recovery target: %v", failures)
	}
	if len(confirmedFailures(recoveryTargets(healthy), failures)) != 0 ||
		len(confirmedFailures(failures, recoveryTargets(frozen))) != 1 {
		t.Fatal("a media freeze should only trigger recovery when confirmed")
	}
}
