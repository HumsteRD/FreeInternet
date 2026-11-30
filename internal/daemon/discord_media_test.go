package daemon

import (
	"testing"

	"fi/internal/probe"
)

// Замирание картинок Discord — важный сбой: он должен входить в периодическую проверку,
// не считаться второстепенным и запускать переподбор, если до этого Discord работал.
func TestDiscordMediaFreezeTriggersSelect(t *testing.T) {
	var ok, frozen []probe.Result
	found := false
	for _, target := range checkTargets(nil, false) {
		ok = append(ok, probe.Result{Target: target, Status: probe.OK})
		status := probe.OK
		if target.Host == "media.discordapp.net" {
			status, found = probe.Freeze16K, true
		}
		frozen = append(frozen, probe.Result{Target: target, Status: status})
	}
	if !found {
		t.Fatal("картинки Discord (media.discordapp.net) не входят в периодическую проверку")
	}
	if minorOnly(frozen) {
		t.Error("замирание картинок Discord посчитано второстепенным — подбор не запустится")
	}
	if !regressed(summarize(ok), summarize(frozen)) {
		t.Error("замирание картинок Discord не считается поломкой, которую лечит подбор")
	}
}
