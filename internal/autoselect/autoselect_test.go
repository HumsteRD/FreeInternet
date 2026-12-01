package autoselect

import (
	"testing"

	"fi/internal/probe"
	"fi/internal/selector"
)

func TestPick(t *testing.T) {
	res := func(host string, st probe.Status) probe.Result {
		return probe.Result{Target: probe.Target{Name: host, Group: "g", Host: host, Weight: 1}, Status: st}
	}
	baseline := selector.NewRun(selector.Baseline, []probe.Result{res("a", probe.OK), res("b", probe.TLSReset), res("dead", probe.TCPFail)})

	c, ok := Pick([]selector.Run{
		baseline,
		{Strategy: "broken", Error: "не запустилась"},
		selector.NewRun("A", []probe.Result{res("a", probe.OK), res("b", probe.OK), res("dead", probe.TCPFail)}),
	})
	if !ok || c.Best.Strategy != "A" || !c.Needed || len(c.Dropped) != 1 {
		t.Fatalf("Pick = %+v, %v", c, ok)
	}

	c, ok = Pick([]selector.Run{
		baseline,
		selector.NewRun("B", []probe.Result{res("a", probe.OK), res("b", probe.TLSReset), res("dead", probe.TCPFail)}),
	})
	if !ok || c.Needed {
		t.Errorf("стратегия не лучше сети без обхода, но Needed = %v", c.Needed)
	}

	if _, ok := Pick([]selector.Run{baseline, {Strategy: "broken", Error: "x"}}); ok {
		t.Error("ни одна стратегия не запустилась, но Pick вернул выбор")
	}
}

// TestPickSkipsInternetKillers: стратегия, при которой не открывается контрольный сайт,
// не выбирается, даже если остальное у неё открылось лучше.
func TestPickSkipsInternetKillers(t *testing.T) {
	res := func(host, group string, st probe.Status) probe.Result {
		return probe.Result{Target: probe.Target{Name: host, Group: group, Host: host, Weight: 1}, Status: st}
	}
	baseline := selector.NewRun(selector.Baseline, []probe.Result{res("a", "g", probe.OK), res("b", "g", probe.TLSReset), res("google", probe.ReferenceGroup, probe.OK), res("yandex", probe.ReferenceGroup, probe.TCPFail)})
	killer := selector.NewRun("ALT5", []probe.Result{res("a", "g", probe.OK), res("b", "g", probe.OK), res("google", probe.ReferenceGroup, probe.TCPFail), res("yandex", probe.ReferenceGroup, probe.OK)})
	safe := selector.NewRun("EXP", []probe.Result{res("a", "g", probe.OK), res("b", "g", probe.TLSReset), res("google", probe.ReferenceGroup, probe.OK), res("yandex", probe.ReferenceGroup, probe.TCPFail)})

	c, ok := Pick([]selector.Run{baseline, killer, safe})
	if !ok || c.Best.Strategy != "EXP" || len(c.Broken) != 1 || c.Broken[0] != "ALT5" {
		t.Fatalf("Pick = %s, broken %v, %v", c.Best.Strategy, c.Broken, ok)
	}
}

func TestPickRecoveryRestoresAffectedTargets(t *testing.T) {
	media := probe.Target{Group: "discord", Host: "media.discordapp.net", Kind: probe.KindImage, Weight: 2}
	video := probe.Target{Group: "youtube", Host: "www.youtube.com", Weight: 3}
	unrelated := probe.Target{Group: "blocked", Host: "other.example", Weight: 4}
	results := func(m, v, u probe.Status) []probe.Result {
		return []probe.Result{{Target: media, Status: m}, {Target: video, Status: v}, {Target: unrelated, Status: u}}
	}
	before := results(probe.Freeze16K, probe.OK, probe.TLSReset)
	recovery := Recovery{Targets: []probe.Target{media}, Previous: before}
	baseline := selector.NewRun(selector.Baseline, before)
	current := selector.NewRun("current", before)
	wrong := selector.NewRun("wrong service", results(probe.Freeze16K, probe.OK, probe.OK))
	tradeoff := selector.NewRun("breaks video", results(probe.OK, probe.TLSReset, probe.OK))
	fixed := selector.NewRun("restores Discord", results(probe.OK, probe.OK, probe.TLSReset))

	if c, ok := PickRecovery([]selector.Run{baseline, current, wrong, tradeoff, fixed}, current.Strategy, recovery); !ok || c.Best.Strategy != fixed.Strategy {
		t.Fatalf("recovery picked %q, want %q", c.Best.Strategy, fixed.Strategy)
	}
	if _, ok := PickRecovery([]selector.Run{baseline, current, wrong, tradeoff}, current.Strategy, recovery); ok {
		t.Fatal("no candidate restored Discord without losing a working service")
	}
	if c, ok := PickRecovery([]selector.Run{baseline, fixed}, current.Strategy, recovery); !ok || c.Best.Strategy != fixed.Strategy {
		t.Fatal("a full screening pass can use the live observation when the current strategy is absent")
	}
	current = selector.NewRun(current.Strategy, results(probe.OK, probe.OK, probe.TLSReset))
	if _, ok := PickRecovery([]selector.Run{baseline, current, fixed}, current.Strategy, recovery); ok {
		t.Fatal("a failure that cleared on the current strategy should not cause a switch")
	}
}
