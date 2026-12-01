// Package autoselect перебирает стратегии на сети пользователя и выбирает лучшую.
package autoselect

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"fi/internal/engine"
	"fi/internal/lists"
	"fi/internal/probe"
	"fi/internal/selector"
	"fi/internal/strategy"
)

type Options struct {
	BaseDir         string // набор: bin/winws.exe, lists/
	GameMode        string
	Games           []string // игры для режима games
	Ipset           lists.IpsetMode
	Targets         []probe.Target
	Prober          *probe.Prober
	RecoveryTargets []probe.Target // Confirmed failures to prioritize in the short screening pass.

	// BaselineName — имя первого прогона, без обхода.
	BaselineName string
	// OnStart вызывается перед прогоном i из total (0 — прогон без обхода).
	OnStart func(i, total int, name string)
	// OnRun вызывается после прогона.
	OnRun func(i, total int, run selector.Run)
	// Heal выгружает зависший драйвер WinDivert, чтобы winws можно было запустить снова.
	Heal func() error
	// StopWhenPerfect — закончить, как только стратегия прошла все проверки: лучше уже не будет,
	// а каждый следующий прогон — ещё десяток секунд без обхода.
	StopWhenPerfect bool
	// Finalists — подбор в два этапа: все стратегии проходят короткий отбор, и полностью
	// проверяются только столько лидеров. 0 — каждая стратегия сразу полной проверкой.
	Finalists int
}

// Run делает прогон без обхода и прогоны стратегий; при отмене ctx возвращает то, что успел.
// Хосты целей, которых нет в списках набора, на время перебора попадают в пользовательский
// список: иначе стратегии их бы не трогали и сравнивать было бы нечего.
func Run(ctx context.Context, o Options, strategies []strategy.Strategy) ([]selector.Run, error) {
	listsDir, err := os.MkdirTemp("", "fi-lists-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(listsDir)

	baseLists := filepath.Join(o.BaseDir, "lists")
	known, err := lists.LoadDomains(filepath.Join(baseLists, "list-general.txt"), filepath.Join(baseLists, "list-google.txt"))
	if err != nil {
		return nil, err
	}
	var extra []string
	for _, h := range probe.Hosts(o.Targets) {
		if !known.Matches(h) {
			extra = append(extra, h)
		}
	}
	if err := lists.Prepare(listsDir, baseLists, extra, o.Ipset); err != nil {
		return nil, err
	}

	screening := o.Finalists > 0 && len(strategies) > o.Finalists+1
	total := len(strategies) + 1
	if screening {
		total += o.Finalists
	}
	name := o.BaselineName
	if name == "" {
		name = selector.Baseline
	}
	o.start(0, total, name)
	runs := []selector.Run{selector.NewRun(name, o.Prober.Run(ctx, o.Targets))}
	o.done(0, total, runs[0])
	references := reachableReferences(runs[0].Results)
	affected := targetSet(o.RecoveryTargets)
	fullRecoveryScore := 0
	for target := range affected {
		fullRecoveryScore += 2 * target.Weight
	}

	gameTCP, gameUDP := strategy.GamePortsFor(o.GameMode, o.Games)
	vars := strategy.Vars{Bin: filepath.Join(o.BaseDir, "bin"), Lists: listsDir, GameTCP: gameTCP, GameUDP: gameUDP}
	exe := filepath.Join(o.BaseDir, "bin", "winws.exe")
	step := 1
	if screening {
		strategies = screen(ctx, o, exe, vars, strategies, runs[0], total)
		step += total - 1 - o.Finalists
	}
	for i, s := range strategies {
		if ctx.Err() != nil {
			break
		}
		o.start(step+i, total, s.Name)
		run := measure(ctx, o, exe, s.Name, s.Expand(vars))
		runs = append(runs, run)
		o.done(step+i, total, run)
		if o.StopWhenPerfect && perfect(run) && preservesReferences(run, references) &&
			weightedReach(run.Results, affected) == fullRecoveryScore {
			break
		}
	}
	return runs, nil
}

// perfect — стратегия запустилась и все цели открылись без замедления.
func perfect(r selector.Run) bool {
	score, max, _ := r.Total()
	return r.Error == "" && max > 0 && score >= max
}

func measure(ctx context.Context, o Options, exe, name string, args []string) selector.Run {
	proc, err := engine.Start(ctx, exe, args)
	var re *engine.RunError
	if err != nil && o.Heal != nil && errors.As(err, &re) && re.WinDivert() && o.Heal() == nil {
		proc, err = engine.Start(ctx, exe, args)
	}
	if err != nil {
		return selector.Run{Strategy: name, Error: err.Error()}
	}
	defer proc.Stop()
	return selector.NewRun(name, o.Prober.Run(ctx, o.Targets))
}

func (o Options) start(i, total int, name string) {
	if o.OnStart != nil {
		o.OnStart(i, total, name)
	}
}

func (o Options) done(i, total int, run selector.Run) {
	if o.OnRun != nil {
		o.OnRun(i, total, run)
	}
}

// RankingSize — сколько лидеров подбора запоминать для быстрого переподбора.
const RankingSize = 5

// Choice — итог подбора.
type Choice struct {
	Best    selector.Run
	Needed  bool           // обход даёт больше, чем сеть без него
	Dropped []probe.Target // цели, не открывшиеся ни в одном прогоне
	Ranking []string       // лучшие стратегии, лучшая первая
	Broken  []string       // стратегии, при которых перестаёт открываться то, что работало без обхода
}

// Pick выбирает стратегию для постоянной работы — лучшую по сумме оценок.
// Первый прогон считается прогоном без обхода. false — ни одна стратегия не запустилась.
func Pick(runs []selector.Run) (Choice, bool) {
	return pick(runs, nil)
}

// Recovery carries the confirmed failures and observations from the running strategy.
type Recovery struct {
	Targets  []probe.Target
	Previous []probe.Result
}

// PickRecovery requires observable improvement on the affected targets. A
// candidate must also keep high-priority targets that the current strategy opened.
func PickRecovery(runs []selector.Run, current string, recovery Recovery) (Choice, bool) {
	previous := recovery.Previous
	for _, run := range runs {
		if run.Strategy == current && run.Error == "" {
			previous = run.Results
			break
		}
	}
	affected := targetSet(recovery.Targets)
	scoreBefore := weightedReach(previous, affected)
	protected := make(map[probe.Target]bool)
	for _, result := range previous {
		if result.Target.Weight >= 2 && result.Target.Host != "" && reached(result) {
			protected[result.Target] = true
		}
	}
	return pick(runs, func(candidate selector.Run) int {
		if candidate.Strategy == current {
			return 0
		}
		for _, result := range candidate.Results {
			if protected[result.Target] && !reached(result) {
				return 0
			}
		}
		return weightedReach(candidate.Results, affected) - scoreBefore
	})
}

func targetSet(targets []probe.Target) map[probe.Target]bool {
	set := make(map[probe.Target]bool, len(targets))
	for _, target := range targets {
		set[target] = true
	}
	return set
}

func weightedReach(results []probe.Result, targets map[probe.Target]bool) int {
	score := 0
	for _, result := range results {
		if !targets[result.Target] {
			continue
		}
		switch result.Status {
		case probe.OK:
			score += 2 * result.Target.Weight
		case probe.Slow:
			score += result.Target.Weight
		}
	}
	return score
}

func pick(runs []selector.Run, recoveryScore func(selector.Run) int) (Choice, bool) {
	if len(runs) == 0 {
		return Choice{}, false
	}
	scored, dropped := selector.DropUnreachable(runs)
	var candidates []selector.Run
	var broken []string
	references := reachableReferences(runs[0].Results)
	bestRecovery := 0
	for i := 1; i < len(runs); i++ {
		run := runs[i]
		if run.Error != "" {
			continue
		}
		if !preservesReferences(run, references) {
			broken = append(broken, run.Strategy)
			continue
		}
		if recoveryScore != nil {
			score := recoveryScore(run)
			if score <= 0 || score < bestRecovery {
				continue
			}
			if score > bestRecovery {
				candidates, bestRecovery = candidates[:0], score
			}
		}
		candidates = append(candidates, scored[i])
	}
	best, ok := selector.BestOverall(candidates)
	if !ok {
		return Choice{Dropped: dropped, Broken: broken}, false
	}
	bestScore, _, _ := best.Total()
	baseScore, _, _ := scored[0].Total()
	return Choice{Best: best, Needed: bestScore > baseScore, Dropped: dropped, Ranking: selector.Rank(candidates, RankingSize), Broken: broken}, true
}

func reachableReferences(results []probe.Result) map[probe.Target]bool {
	references := make(map[probe.Target]bool)
	for _, result := range results {
		if result.Target.Group == probe.ReferenceGroup && reached(result) {
			references[result.Target] = true
		}
	}
	return references
}

func preservesReferences(run selector.Run, references map[probe.Target]bool) bool {
	if len(references) == 0 {
		return true
	}
	actual := reachableReferences(run.Results)
	for target := range references {
		if !actual[target] {
			return false
		}
	}
	return true
}

func reached(result probe.Result) bool {
	return result.Status == probe.OK || result.Status == probe.Slow
}
