// Package daemon — ядро FI: держит движок и списки, проверяет сервисы,
// подбирает стратегию и отвечает окну в трее.
package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"fi/internal/appupdate"
	"fi/internal/autoselect"
	"fi/internal/config"
	"fi/internal/diag"
	"fi/internal/engine"
	"fi/internal/flowseal"
	"fi/internal/lists"
	"fi/internal/probe"
	"fi/internal/selector"
	"fi/internal/strategy"
	"fi/internal/tgproxy"
)

var (
	ErrBusy       = errors.New("уже идёт другая операция")
	errVPN        = errors.New("Интернет идёт через VPN")
	errNoStrategy = errors.New("стратегия ещё не подобрана")
)

const (
	maxRestarts   = 3
	restartWindow = 10 * time.Minute
	restartDelay  = 5 * time.Second
	// Сроки подобраны так, чтобы от поломки до починки проходило не больше ~5 минут: проверка
	// раз в 3 минуты, подтверждение через 20 секунд, быстрый подбор — около минуты.
	autoSelectPause   = 10 * time.Minute // автоподбор не чаще: каждый на минуту прерывает интернет
	retryDelay        = 3 * time.Second  // пауза перед повторной проверкой упавших целей
	confirmDelay      = 20 * time.Second // через сколько подтверждать поломку перед автоподбором
	recheckOffline    = time.Minute      // когда нет связи, следующая проверка скорее обычной
	quietAfterUseless = 20 * time.Minute // пауза, если автоподбор не восстановил сервис
)

// vpnPoll — как часто смотреть, не включился ли VPN: движок надо сразу убрать с адаптера VPN,
// иначе поддельные пакеты стратегии попадают в туннель и ломают соединения внутри него.
var vpnPoll = 3 * time.Second

// Task — долгая операция, которую показывает окно.
type Task struct {
	Kind    string `json:"kind"`            // check, select, base, app
	Quick   bool   `json:"quick,omitempty"` // быстрый подбор среди лидеров прошлого
	Title   string `json:"title"`
	Done    int    `json:"done"`
	Total   int    `json:"total"`
	Current string `json:"current,omitempty"`
}

// Status — всё, что нужно главному окну.
type Status struct {
	Enabled      bool     `json:"enabled"`
	Running      bool     `json:"running"`
	Strategy     string   `json:"strategy,omitempty"`
	Strategies   int      `json:"strategies"`
	StrategyList []string `json:"strategy_list"` // что можно выбрать вручную
	Custom       []string `json:"custom_strategies"`
	ViaWorker    []string `json:"via_worker"` // сайты через воркер
	// ViaWorkerBlocked — те из них, что сами стоят за Cloudflare: воркер к таким не подключается,
	// и они идут напрямую.
	ViaWorkerBlocked []string `json:"via_worker_blocked,omitempty"`
	// ViaWorkerBrowsers — FI ставит в Windows сценарий прокси, чтобы сайты через воркер шли и в браузерах.
	ViaWorkerBrowsers bool `json:"via_worker_browsers"`
	YouTubeViaWorker  bool `json:"youtube_via_worker"` // свежие ролики YouTube через воркер
	// YouTubeBlocked — провайдер закрыл по адресу видеосервер YouTube: окно предлагает воркер.
	YouTubeBlocked bool            `json:"youtube_blocked"`
	Ipset          lists.IpsetMode `json:"ipset"`
	PausedUntil    time.Time       `json:"paused_until,omitzero"` // обход на паузе: когда включится сам
	Presets        []PresetStatus  `json:"presets"`
	GameMode       string          `json:"game_mode"`
	ActiveMatch    string          `json:"active_match,omitempty"`
	Games          []string        `json:"games"`
	GameList       []strategy.Game `json:"game_profiles"`
	AutoFix        bool            `json:"auto_fix"`
	Error          string          `json:"error,omitempty"`
	Conflict       []string        `json:"conflict,omitempty"`    // другие обходы, из-за которых движок не запущен
	VPN            string          `json:"vpn,omitempty"`         // интернет идёт через этот VPN: проверки видят его сеть
	AntiCheat      string          `json:"anti_cheat,omitempty"`  // идёт игра с этим античитом: обход не перезапускается
	QUICOff        bool            `json:"browser_quic_off"`      // FI запретил браузерам QUIC
	QUICAuto       bool            `json:"quic_auto"`             // FI может запретить QUIC сам
	DNSProblem     bool            `json:"dns_problem"`           // системный DNS не отвечает
	PublicDNS      bool            `json:"public_dns"`            // FI переключил адаптер на публичный DNS
	SelectNote     string          `json:"select_note,omitempty"` // почему последний подбор прерван или что он исправил
	Task           *Task           `json:"task,omitempty"`
	Services       []Service       `json:"services"`
	CheckedAt      time.Time       `json:"checked_at,omitzero"`
	Sites          []config.Site   `json:"sites"`
	Telegram       TelegramStatus  `json:"telegram"`
	// Cloudflare — свой воркер: настройка по токену и расход бесплатного тарифа.
	Cloudflare CloudflareStatus `json:"cloudflare"`
	// Programs — программы, которые запускаются из FI через Cloudflare.
	Programs ProgramsStatus `json:"programs"`
	Base     BaseStatus     `json:"base"`
	App      AppStatus      `json:"app"`
}

type Daemon struct {
	dataDir string
	log     *slog.Logger
	prober  *probe.Prober

	engineMu sync.Mutex // запуск и остановка движка — строго по одному
	tasks    sync.WaitGroup

	mu         sync.Mutex
	runCtx     context.Context
	cfg        config.Config
	strategies []strategy.Strategy // набор и свои — из них выбирают и подбирают
	// baseStrategies — стратегии установленного набора, custom — свои стратегии человека.
	baseStrategies []strategy.Strategy
	custom         []strategy.Strategy
	baseErr        error
	proc           *engine.Process
	engineIf       uint32 // движок перехватывает только этот адаптер, потому что включён VPN; 0 — все
	engineErr      string
	conflict       []string // другие обходы, найденные при последнем запуске движка
	restarts       []time.Time
	task           *Task
	cancelTask     context.CancelFunc
	services       []Service
	checkedAt      time.Time
	checkedVPN     string
	lastSelect     time.Time

	tg       *tgproxy.Server
	tgStop   context.CancelFunc
	tgDone   chan struct{}
	tgErr    string
	tgCF     []string  // общие домены Cloudflare (tg-ws-proxy)
	tgCFAt   time.Time // когда их обновляли
	web      *tgproxy.WebProxy
	webDone  chan struct{}
	webErr   string
	tgCtx    context.Context   // пока работает прокси Telegram: в нём живут и его спутники
	apps     *tgproxy.AppProxy // прокси программ, запущенных через Cloudflare; nil — программ нет
	appsStop context.CancelFunc
	appsDone chan struct{}
	appsErr  string
	// Cloudflare (cloudflare.go): расход воркера между перезапусками прокси, ход настройки по
	// токену, есть ли сохранённый токен и принял ли его Cloudflare, когда пробовали обновить воркер.
	usage         tgproxy.WorkerUsage
	usageSaved    string // что уже лежит в worker-usage.json: без изменений файл не переписывается
	cfSetup       *WorkerSetup
	cfHasToken    bool
	cfTokenErr    string
	cfUpdateTried time.Time
	pumpChecked   string // для какого прокси, воркера и версии пересылка уже проверена
	antiCheat     string // запущенный античит: пока он есть, обход не перезапускается
	matchGame     string
	game          gameWatch // проверки интернета, пока идёт игра с античитом
	lastResults   []probe.Result
	dnsBroken     bool  // системный DNS не отвечает: браузер может не открывать сайты
	quicFails     int   // проверок подряд, где не прошёл только QUIC
	workerVer     int   // версия кода воркера; 0 — не знаем
	workerKeyOK   *bool // в воркере код с ключом FI; nil — не проверяли
	// workerRetries — сколько раз подряд воркер не ответил при проверке версии.
	workerRetries int

	http          *http.Client
	base          manifest // установленный набор
	latest        flowseal.Release
	latestChecked time.Time
	updateErr     string

	vpn                 string         // VPN-адаптер, через который шёл интернет при последней проверке
	tgRoute             string         // каким путём прокси Telegram дошёл до Telegram при последней проверке
	selectNote          string         // для окна: почему подбор прерван или почему стратегия сменилась сама
	quietUntil          time.Time      // до этого времени автоподбор не запускается: прошлый ничего не нашёл
	fullRecoveryTargets []probe.Target // Retry these failures with all strategies after a quick attempt.

	ytNode     cachedNode // видеосервер YouTube этой сети (кэш провайдера)
	ytFallback cachedNode // запасной видеосервер Google: с него идут свежие и редкие ролики

	appLatest  appupdate.Manifest
	appChecked time.Time
	appErr     string
}

// New загружает настройки и набор стратегий из dataDir.
func New(dataDir string, log *slog.Logger) (*Daemon, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, err
	}
	if err := secureDir(dataDir); err != nil {
		log.Warn("папка данных не защищена от записи пользователями", "dir", dataDir, "err", err)
	}
	removeOldBase(dataDir) // остаток прошлого обновления набора: при старте службы движок ещё не работает
	cfg, err := config.Load(configPath(dataDir))
	if err != nil {
		log.Warn("настройки повреждены, взяты по умолчанию", "err", err)
	}
	d := &Daemon{
		dataDir: dataDir,
		log:     log,
		prober:  probe.New(),
		cfg:     cfg,
		runCtx:  context.Background(),
		http:    &http.Client{Timeout: 5 * time.Minute, Transport: probe.Transport()},
	}
	d.baseStrategies, d.base, d.baseErr = loadBase(cfg.BaseDir)
	d.loadCustom()
	d.rebuildStrategiesLocked()
	d.ensureTelegramSecret()
	d.ensureWorkerKey()
	d.ensureFamilies()
	d.loadCFCache()
	d.loadUsage()
	d.cfHasToken = d.loadToken() != ""
	return d, nil
}

func configPath(dataDir string) string { return filepath.Join(dataDir, "config.json") }

func (d *Daemon) listsDir() string { return filepath.Join(d.dataDir, "lists") }

func (d *Daemon) saveLocked() error { return config.Save(configPath(d.dataDir), d.cfg) }

// Run держит обход включённым по настройкам и периодически проверяет сервисы — до отмены ctx.
func (d *Daemon) Run(ctx context.Context) error {
	d.mu.Lock()
	d.runCtx = ctx
	enabled := d.cfg.Enabled
	d.mu.Unlock()
	if enabled {
		if err := d.startEngine(); err != nil {
			d.log.Warn("обход не запущен", "err", err)
		}
	}
	d.startTelegram()
	d.applyMiniAppsPolicy() // после обновления FI или ручной правки реестра
	d.tasks.Add(2)
	go func() {
		defer d.tasks.Done()
		d.refreshCF(ctx, false)
	}()
	go func() {
		defer d.tasks.Done()
		d.watchVPN(ctx)
	}()

	// Первая проверка вскоре после старта, чтобы окно сразу показало состояние.
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			d.CancelTask()
			d.tasks.Wait()
			d.saveUsage()
			d.stopTelegram()
			d.stopEngine()
			return nil
		case <-timer.C:
			d.retryPrograms()
			if d.matchQuiet() {
				d.saveUsage()
				timer.Reset(10 * time.Second)
				continue
			}
			soon := d.periodicCheck(ctx)
			d.maybeAutoUpdate(ctx)
			d.maybeAppUpdate(ctx)
			d.refreshCF(ctx, false)
			d.markCloudflareSites(ctx)
			d.saveUsage()
			d.mu.Lock()
			every := max(time.Duration(d.cfg.CheckEvery), time.Minute)
			d.mu.Unlock()
			if soon {
				every = min(every, recheckOffline)
			}
			timer.Reset(every)
		}
	}
}

// Status возвращает снимок состояния.
func (d *Daemon) Status() Status {
	vpn := diag.InternetVPN() // сейчас, а не при прошлой проверке: окно предупреждает до подбора
	d.mu.Lock()
	defer d.mu.Unlock()
	st := Status{
		Enabled:           d.cfg.Enabled,
		Running:           d.proc != nil,
		Strategy:          d.cfg.Strategy,
		Strategies:        len(d.strategies),
		StrategyList:      strategyNames(d.strategies),
		Custom:            d.customNamesLocked(),
		ViaWorker:         slices.Clone(d.cfg.ViaWorker),
		ViaWorkerBrowsers: d.cfg.ViaWorkerBrowsers,
		YouTubeViaWorker:  d.cfg.YouTubeViaWorker,
		YouTubeBlocked:    youtubeBlocked(d.lastResults),
		Ipset:             d.cfg.Ipset,
		PausedUntil:       d.cfg.PausedUntil,
		Presets:           d.presetStatusLocked(),
		GameMode:          d.cfg.GameMode,
		ActiveMatch:       d.matchGame,
		Games:             slices.Clone(d.cfg.Games),
		GameList:          strategy.Games,
		AutoFix:           d.cfg.AutoFix,
		Services:          slices.Clone(d.services),
		Conflict:          slices.Clone(d.conflict),
		VPN:               vpn,
		AntiCheat:         d.antiCheat,
		QUICOff:           d.cfg.BrowserQUICOff,
		QUICAuto:          d.cfg.QUICAuto,
		DNSProblem:        d.dnsBroken,
		PublicDNS:         d.cfg.PublicDNS,
		SelectNote:        d.selectNote,
		CheckedAt:         d.checkedAt,
		Sites:             slices.Clone(d.cfg.Sites),
	}
	if d.task != nil {
		task := *d.task
		st.Task = &task
	}
	st.Telegram = d.telegramStatusLocked(vpn)
	if d.checkedVPN != vpn {
		st.Services, st.CheckedAt = nil, time.Time{}
		st.DNSProblem, st.YouTubeBlocked = false, false
	}
	if d.tg != nil {
		st.ViaWorkerBlocked = d.tg.KnownBehindCloudflare(d.cfg.ViaWorker)
	}
	st.Cloudflare = d.cloudflareStatusLocked()
	st.Programs = d.programsStatusLocked()
	st.Base = d.baseStatusLocked()
	st.App = d.appStatusLocked()
	switch {
	case d.baseErr != nil:
		st.Error = d.baseErr.Error()
	case d.engineErr != "":
		st.Error = d.engineErr
	case d.cfg.Enabled && d.cfg.Strategy == "":
		st.Error = errNoStrategy.Error()
	}
	return st
}

// SetEnabled включает или выключает обход и отменяет паузу. Включить во время игры с античитом
// нельзя: запуск застрял бы в драйвере WinDivert. Выключить можно всегда.
func (d *Daemon) SetEnabled(on bool) error {
	d.mu.Lock()
	running := d.proc != nil
	d.mu.Unlock()
	if on && !running {
		if err := restartAllowed(); err != nil {
			return err
		}
	}
	d.mu.Lock()
	if d.task != nil && d.task.Kind == "select" {
		d.mu.Unlock()
		return ErrBusy
	}
	d.cfg.Enabled, d.cfg.PausedUntil = on, time.Time{}
	err := d.saveLocked()
	d.mu.Unlock()
	if err != nil {
		return err
	}
	if !on {
		d.stopEngine()
		return nil
	}
	return d.startEngine()
}

// SetGameMode меняет игровой режим и перезапускает движок с новыми портами.
func (d *Daemon) SetGameMode(mode string) error {
	if !slices.Contains([]string{"off", "match", "games", "tcp", "udp", "all"}, mode) {
		return fmt.Errorf("неизвестный игровой режим %q", mode)
	}
	if err := restartAllowed(); err != nil {
		return err
	}
	d.mu.Lock()
	if d.task != nil && d.task.Kind == "select" {
		d.mu.Unlock()
		return ErrBusy
	}
	previous := d.cfg.GameMode
	oldTCP, oldUDP := strategy.GamePortsFor(previous, d.cfg.Games)
	newTCP, newUDP := strategy.GamePortsFor(mode, d.cfg.Games)
	restart := d.proc != nil && (oldTCP != newTCP || oldUDP != newUDP)
	d.cfg.GameMode = mode
	err := d.saveLocked()
	if err != nil {
		d.cfg.GameMode = previous
	}
	d.mu.Unlock()
	if err != nil || !restart {
		return err
	}
	d.stopEngine()
	return d.startEngine()
}

func strategyNames(list []strategy.Strategy) []string {
	names := make([]string, len(list))
	for i, s := range list {
		names[i] = s.Name
	}
	return names
}

// SetStrategy ставит выбранную вручную стратегию и перезапускает движок.
func (d *Daemon) SetStrategy(name string) error {
	if err := restartAllowed(); err != nil {
		return err
	}
	d.mu.Lock()
	if d.task != nil && d.task.Kind == "select" {
		d.mu.Unlock()
		return ErrBusy
	}
	if !hasStrategy(d.strategies, name) {
		d.mu.Unlock()
		return fmt.Errorf("стратегии %q нет в наборе", name)
	}
	d.cfg.Strategy = name
	err := d.saveLocked()
	enabled, running := d.cfg.Enabled, d.proc != nil
	d.mu.Unlock()
	if err != nil {
		return err
	}
	if running {
		d.stopEngine()
	}
	if !enabled {
		return nil
	}
	return d.startEngine()
}

// SetAutoFix включает или выключает автоматический переподбор.
func (d *Daemon) SetAutoFix(on bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.cfg.AutoFix = on
	return d.saveLocked()
}

// CancelTask отменяет подбор стратегии, если он идёт.
func (d *Daemon) CancelTask() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.cancelTask != nil {
		d.cancelTask()
	}
}

// ─── Движок ───────────────────────────────────────────────────────────────

func (d *Daemon) startEngine() error {
	d.engineMu.Lock()
	defer d.engineMu.Unlock()

	iface := engineIface()
	d.mu.Lock()
	if d.proc != nil {
		d.mu.Unlock()
		return nil
	}
	exe, args, err := d.engineArgsLocked()
	d.mu.Unlock()
	if iface != 0 {
		// Фильтр WinDivert — общий для всех профилей, поэтому стоит первым, рядом с --wf-tcp.
		args = append([]string{fmt.Sprintf("--wf-iface=%d", iface)}, args...)
	}

	var others []string
	if err == nil {
		if found, cerr := engine.Conflicts(); cerr == nil && len(found) > 0 {
			others = found
			err = fmt.Errorf("работает другой обход (%s) — остановите его", strings.Join(found, ", "))
		}
	}
	var proc *engine.Process
	if err == nil {
		proc, err = d.startWinws(exe, args)
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	d.conflict = others
	if err != nil {
		var re *engine.RunError
		if errors.As(err, &re) {
			d.log.Warn("winws не запустился", "reason", re.Reason(), "output", re.Output)
		}
		d.engineErr = engineErrorText(err)
		return err
	}
	d.proc, d.engineIf, d.engineErr = proc, iface, ""
	if iface != 0 {
		d.log.Info("обход запущен мимо VPN", "strategy", d.cfg.Strategy, "if", iface)
	} else {
		d.log.Info("обход запущен", "strategy", d.cfg.Strategy)
	}
	go d.watch(proc)
	return nil
}

// engineIface — адаптер, которым надо ограничить движок: при включённом VPN — тот, через который
// VPN выходит в сеть. Так обход работает для трафика мимо VPN и не трогает туннель. 0 — без
// ограничений: VPN нет или обычный адаптер не найден.
var engineIface = func() uint32 { return ifaceFor(netRoute()) }

// netRoute — VPN, через который идёт интернет, и обычный адаптер под ним; подменяется в тестах.
var netRoute = diag.InternetRoute

func ifaceFor(vpn string, physical uint32) uint32 {
	if vpn == "" {
		return 0
	}
	return physical
}

// watchVPN следит за VPN. Когда он включается или выключается, движок перезапускается
// (при VPN — только на обычном адаптере), прокси Telegram бросает соединения через прежний
// путь, а после выключения VPN сразу проверяются сервисы. Смена засчитывается, только если
// держится два опроса подряд: VPN при подключении пересоздаёт адаптер, а дёргать движок
// и Telegram на каждый такой всплеск незачем.
func (d *Daemon) watchVPN(ctx context.Context) {
	tick := time.NewTicker(vpnPoll)
	defer tick.Stop()
	last, _ := netRoute()
	pending, seen := last, 0
	lastAC := ""
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		// Игра с античитом: обход держим как есть, перезапуски — после неё.
		if ac := antiCheat(); ac != lastAC {
			d.mu.Lock()
			d.antiCheat = ac
			d.game = gameWatch{at: time.Now()}
			d.mu.Unlock()
			if ac != "" {
				d.log.Info("запущена игра с античитом — обход работает, но не перезапускается до выхода из неё", "anticheat", ac)
			} else {
				d.log.Info("игра с античитом закрыта", "anticheat", lastAC)
				d.afterGame()
			}
			lastAC = ac
		} else if ac != "" {
			d.guardGame(ctx, ac)
		}
		quiet := d.refreshMatch(lastAC)
		d.resumeIfDue(lastAC != "" || quiet)
		vpn, physical := netRoute()
		changed := vpn != last
		if changed {
			if vpn != pending {
				pending, seen = vpn, 0
			}
			if seen++; seen < 2 {
				continue
			}
			last = vpn
		}

		want := ifaceFor(vpn, physical)
		d.mu.Lock()
		restart := d.proc != nil && d.engineIf != want && lastAC == "" && !quiet
		d.mu.Unlock()
		if restart {
			if want != 0 {
				d.log.Info("включился VPN — обход перезапускается мимо его адаптера", "if", want)
			} else {
				d.log.Info("VPN выключен — обход перезапускается на всех адаптерах")
			}
			d.stopEngine()
			if err := d.startEngine(); err != nil {
				d.log.Warn("обход не перезапущен", "err", err)
			}
		}
		if changed {
			d.networkChanged(vpn)
		}
	}
}

// afterGame — игра с античитом закрылась: если обход за это время упал, поднимаем его сразу,
// а не через несколько минут, и со всем лечением драйвера.
func (d *Daemon) afterGame() {
	d.mu.Lock()
	down := d.cfg.Enabled && d.proc == nil && d.task == nil && d.baseErr == nil && d.cfg.Strategy != "" && d.matchGame == ""
	d.mu.Unlock()
	if !down {
		return
	}
	if err := d.startEngine(); err != nil {
		d.log.Warn("обход после игры не запущен", "err", err)
	}
}

// networkChanged — интернет пошёл через VPN или снова напрямую.
func (d *Daemon) networkChanged(vpn string) {
	d.noteVPN(vpn)
	d.mu.Lock()
	tg, web := d.tg, d.web
	d.fullRecoveryTargets = nil
	d.lastResults = nil
	d.services, d.checkedAt = nil, time.Time{}
	d.ytNode, d.ytFallback = cachedNode{}, cachedNode{}
	d.mu.Unlock()
	if tg != nil {
		tg.NetworkChanged()
	}
	if web != nil {
		web.NetworkChanged()
	}
	if vpn == "" && !d.matchQuiet() {
		d.recheckSoon() // без VPN проверки снова честные — не ждём следующей плановой
	}
}

// startWinws запускает winws. Если не открылся драйвер WinDivert — обычно он завис после
// прошлого запуска, — драйвер выгружается и winws запускается ещё раз: без этого обход
// не заработал бы до перезагрузки.
//
// Если драйвер застрял в фильтрах Windows (FWP_E_IN_USE — так бывает после игры с античитом),
// лечение идёт по шагам, от мягкого к жёсткому: закрыть оставшиеся процессы winws, выгрузить
// драйвер, перезапустить службу базовой фильтрации Windows. Перезагрузка — только если не
// помогло и это. Пока античит загружен, лечить бесполезно — ждём выхода из игры.
func (d *Daemon) startWinws(exe string, args []string) (*engine.Process, error) {
	proc, err := engine.Start(context.Background(), exe, args)
	var re *engine.RunError
	if err == nil || !errors.As(err, &re) || !re.WinDivert() {
		return proc, err
	}
	if ac := antiCheat(); ac != "" {
		d.log.Warn("драйвер WinDivert не открылся, пока загружен античит — дождусь выхода из игры", "anticheat", ac, "reason", re.Reason())
		return nil, err
	}
	d.log.Warn("драйвер WinDivert не открылся — выгружаю его и запускаю снова", "reason", re.Reason(), "output", re.Output)
	if n := killWinws(); n > 0 {
		d.log.Info("закрыты оставшиеся процессы winws", "count", n)
	}
	if uerr := healWinDivert(); uerr != nil {
		d.log.Warn("драйвер WinDivert не выгружен", "err", uerr)
	}
	proc, err = engine.Start(context.Background(), exe, args)
	if err == nil {
		d.log.Info("драйвер WinDivert перезапущен, обход работает")
		return proc, nil
	}
	if !errors.As(err, &re) || !re.WFPInUse() {
		return nil, err
	}
	d.log.Warn("фильтры WinDivert застряли в Windows — перезапускаю службу базовой фильтрации (BFE)")
	if rerr := resetWFP(); rerr != nil {
		d.log.Warn("служба базовой фильтрации перезапущена не полностью", "err", rerr)
	}
	healWinDivert()
	proc, err = engine.Start(context.Background(), exe, args)
	if err == nil {
		d.log.Info("фильтры Windows сброшены без перезагрузки, обход работает")
	}
	return proc, err
}

// Подмены для тестов.
var (
	// healWinDivert выгружает драйвер WinDivert, если его не держит другой обход.
	healWinDivert = diag.UnloadWinDivert
	// antiCheat — загруженный античит; пока он есть, обход нельзя перезапускать.
	antiCheat = diag.AntiCheat
	resetWFP  = diag.ResetWFP
	killWinws = diag.KillWinws
)

// errAntiCheat — отказ перезапустить обход, пока идёт игра с античитом.
func errAntiCheat(ac string) error {
	return fmt.Errorf("запущена игра с античитом %s: перезапуск обхода сейчас сломал бы драйвер WinDivert до перезагрузки. Повторите после выхода из игры", ac)
}

// restartAllowed — можно ли сейчас перезапускать обход (подбор, смена стратегии, переход на VPN).
func restartAllowed() error {
	if ac := antiCheat(); ac != "" {
		return errAntiCheat(ac)
	}
	return nil
}

// engineErrorText — ошибка движка для окна: коротко и с тем, что делать.
func engineErrorText(err error) string {
	var re *engine.RunError
	switch {
	case errors.As(err, &re) && re.WinDivert() && antiCheat() != "":
		return "Драйвер WinDivert занят античитом (" + antiCheat() + "). Выйдите из игры — FI сам запустит обход снова, перезагрузка не нужна."
	case errors.As(err, &re) && re.WinDivert():
		return "Драйвер WinDivert не запускается, и перезапустить его не удалось — перезагрузите компьютер. Причина: " + re.Reason()
	}
	return err.Error()
}

func (d *Daemon) engineArgsLocked() (string, []string, error) {
	if d.baseErr != nil {
		return "", nil, d.baseErr
	}
	i := slices.IndexFunc(d.strategies, func(s strategy.Strategy) bool { return s.Name == d.cfg.Strategy })
	if i < 0 {
		return "", nil, errNoStrategy
	}
	if err := lists.Prepare(d.listsDir(), filepath.Join(d.cfg.BaseDir, "lists"), d.bypassHostsLocked(), d.cfg.Ipset); err != nil {
		return "", nil, fmt.Errorf("списки: %w", err)
	}
	gameTCP, gameUDP := strategy.GamePortsFor(d.cfg.GameMode, d.cfg.Games)
	args := d.strategies[i].Expand(strategy.Vars{
		Bin:     filepath.Join(d.cfg.BaseDir, "bin"),
		Lists:   d.listsDir(),
		GameTCP: gameTCP,
		GameUDP: gameUDP,
	})
	return filepath.Join(d.cfg.BaseDir, "bin", "winws.exe"), args, nil
}

func (d *Daemon) stopEngine() {
	d.engineMu.Lock()
	defer d.engineMu.Unlock()
	d.mu.Lock()
	proc := d.proc
	d.proc = nil
	d.mu.Unlock()
	if proc != nil {
		proc.Stop()
		d.log.Info("обход остановлен")
	}
}

// watch перезапускает движок, если он завершился сам. Больше maxRestarts падений
// за restartWindow — дело не в случайности: движок остаётся выключенным, причина видна в статусе.
func (d *Daemon) watch(proc *engine.Process) {
	<-proc.Done()
	d.mu.Lock()
	if d.proc != proc { // остановлен намеренно
		d.mu.Unlock()
		return
	}
	d.proc = nil
	d.engineErr = engineErrorText(proc.Err())
	now := time.Now()
	d.restarts = append(slices.DeleteFunc(d.restarts, func(t time.Time) bool { return now.Sub(t) > restartWindow }), now)
	retry := len(d.restarts) <= maxRestarts && d.cfg.Enabled
	d.mu.Unlock()

	var output string
	if re, ok := proc.Err().(*engine.RunError); ok {
		output = re.Output
	}
	d.log.Warn("движок завершился", "err", proc.Err(), "retry", retry, "output", output)
	if !retry {
		return
	}
	time.Sleep(restartDelay)
	d.mu.Lock()
	retry = d.cfg.Enabled && d.proc == nil && d.task == nil && d.antiCheat == "" && d.matchGame == ""
	d.mu.Unlock()
	if retry {
		d.startEngine()
	}
}

// ─── Проверки и подбор ────────────────────────────────────────────────────

func (d *Daemon) beginTask(t *Task) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.task != nil {
		return false
	}
	d.task = t
	return true
}

func (d *Daemon) endTask() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.task, d.cancelTask = nil, nil
}

func (d *Daemon) progress(done, total int, current string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.task != nil {
		d.task.Done, d.task.Total, d.task.Current = done, total, current
	}
}

// Check проверяет сервисы при текущем состоянии обхода.
func (d *Daemon) Check(ctx context.Context) ([]Service, error) {
	if !d.beginTask(&Task{Kind: "check", Title: "Проверка сервисов"}) {
		return nil, ErrBusy
	}
	defer d.endTask()
	// Проверку можно прервать: подбор стратегии, запущенный человеком, важнее.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	d.mu.Lock()
	d.cancelTask = cancel
	d.mu.Unlock()
	return d.check(ctx)
}

// preemptCheck прерывает идущую проверку сервисов и ждёт, пока она закончится. false — служба
// занята чем-то, что прерывать нельзя.
func (d *Daemon) preemptCheck() bool {
	d.mu.Lock()
	if d.task == nil || d.task.Kind != "check" || d.cancelTask == nil {
		free := d.task == nil
		d.mu.Unlock()
		return free
	}
	d.cancelTask()
	d.mu.Unlock()
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		d.mu.Lock()
		free := d.task == nil
		d.mu.Unlock()
		if free {
			return true
		}
	}
	return false
}

func (d *Daemon) check(ctx context.Context) ([]Service, error) {
	node, fallback := d.youtubeNode(ctx), d.youtubeFallback(ctx)
	vpn := diag.InternetVPN()
	d.mu.Lock()
	srv := d.tg
	viaWorker := d.cfg.YouTubeViaWorker && srv != nil && srv.Worker != ""
	monitor := *d.prober
	if d.sitesPACLocked(vpn) != "" {
		endpoint := &url.URL{Scheme: "http", Host: miniAppsAddr(d.cfg.Telegram.Port)}
		transport := &http.Transport{Proxy: http.ProxyURL(endpoint), TLSHandshakeTimeout: monitor.ConnectTimeout}
		defer transport.CloseIdleConnections()
		monitor.DiscordImages = &http.Client{Transport: transport, Timeout: 2*monitor.ConnectTimeout + monitor.StallTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	targets := probe.WithYouTubeFallback(probe.WithYouTubeNode(checkTargets(d.cfg.MainSites(), srv != nil), node), fallback)
	if d.cfg.BrowserQUICOff {
		targets = dropQUIC(targets)
	}
	d.mu.Unlock()

	var tgResult probe.Result
	var wg sync.WaitGroup
	if srv != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tgResult = d.telegramResult(ctx, srv)
		}()
	}
	results := monitor.Run(ctx, targets)
	// Сбои бывают случайными: упавшие цели через несколько секунд проверяются ещё раз,
	// и в окне остаётся второй результат.
	if failed := failedTargets(results); len(failed) > 0 && ctx.Err() == nil {
		select {
		case <-time.After(retryDelay):
			results = mergeRetry(results, monitor.Run(ctx, failed))
		case <-ctx.Done():
		}
	}
	if viaWorker {
		throughWorker(ctx, srv, results)
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if srv != nil {
		results = append(results, tgResult)
	}
	services := summarize(results)

	if diag.InternetVPN() != vpn {
		return nil, context.Canceled
	}
	d.noteVPN(vpn)
	if vpn == "" { // через VPN DNS отвечает VPN-клиент — о роутере судить нельзя
		d.noteDNS(results)
	}
	d.mu.Lock()
	d.lastResults = results
	prev := d.services
	d.services, d.checkedAt, d.checkedVPN = services, time.Now(), vpn
	d.mu.Unlock()
	for _, line := range changes(prev, services) {
		d.log.Info("сервис", "state", line)
	}
	return services, nil
}

// noteVPN запоминает, идёт ли интернет через VPN, и пишет в журнал, когда это меняется.
func (d *Daemon) noteVPN(vpn string) {
	d.mu.Lock()
	changed := vpn != d.vpn
	d.vpn = vpn
	d.mu.Unlock()
	switch {
	case !changed:
	case vpn != "":
		d.log.Info("интернет идёт через VPN — проверки и автоподбор на паузе", "adapter", vpn)
	default:
		d.log.Info("интернет снова идёт напрямую, без VPN")
	}
}

// telegramResult проверяет прокси для Telegram его собственными путями — так же, как
// соединяются клиенты, в том числе через Cloudflare.
func (d *Daemon) telegramResult(ctx context.Context, srv *tgproxy.Server) probe.Result {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	start := time.Now()
	r := probe.Result{Target: probe.Target{Name: "Telegram: прокси", Group: "telegram", Kind: probe.KindWS, Weight: 2}}
	route, err := srv.Probe(ctx)
	if err != nil && ctx.Err() == nil {
		// Одна неудача — ещё не поломка: общие домены Cloudflare иногда отвечают 503.
		route, err = srv.Probe(ctx)
	}
	r.Duration = time.Since(start)
	d.mu.Lock()
	if err != nil {
		r.Status, r.Detail = probe.TCPFail, err.Error()
		d.tgRoute = ""
	} else {
		r.Status, r.Detail = probe.OK, route
		d.tgRoute = route
	}
	d.mu.Unlock()
	return r
}

// cachedNode — видеосервер, адрес которого узнаём раз в сутки.
type cachedNode struct {
	host string
	at   time.Time // когда его узнавали
}

// youtubeNode — видеосервер YouTube этой сети; пока он не известен, проверяется общий redirector.
func (d *Daemon) youtubeNode(ctx context.Context) string {
	return d.lookupNode(ctx, &d.ytNode, "видеосервер YouTube", probe.FindYouTubeNode)
}

// youtubeFallback — запасной видеосервер Google; пока он не известен, его проверки нет.
func (d *Daemon) youtubeFallback(ctx context.Context) string {
	return d.lookupNode(ctx, &d.ytFallback, "запасной видеосервер YouTube", probe.FindYouTubeFallback)
}

// lookupNode узнаёт адрес видеосервера раз в сутки, после неудачи повторяет через час.
func (d *Daemon) lookupNode(ctx context.Context, n *cachedNode, what string, find func(context.Context, *http.Client) (string, error)) string {
	d.mu.Lock()
	host, at := n.host, n.at
	d.mu.Unlock()
	again := 24 * time.Hour
	if host == "" {
		again = time.Hour
	}
	if !at.IsZero() && time.Since(at) < again {
		return host
	}

	found, err := find(ctx, probe.DirectClient)
	d.mu.Lock()
	defer d.mu.Unlock()
	n.at = time.Now()
	if err != nil {
		if ctx.Err() == nil {
			d.log.Warn(what+" не определён", "err", err)
		}
		return n.host
	}
	if found != n.host {
		d.log.Info(what, "host", found)
	}
	n.host = found
	return found
}

// recheckSoon пересчитывает состояние сервисов в фоне — например, после изменения списка сайтов.
func (d *Daemon) recheckSoon() {
	d.mu.Lock()
	ctx := d.runCtx
	d.tasks.Add(1)
	d.mu.Unlock()
	go func() {
		defer d.tasks.Done()
		if _, err := d.Check(ctx); err != nil && !errors.Is(err, ErrBusy) && ctx.Err() == nil {
			d.log.Warn("проверка после изменения списка сайтов не удалась", "err", err)
		}
	}()
}

// periodicCheck проверяет сервисы и, если включена автопочинка, подбирает стратегию заново,
// когда сервис сломался. true — связи нет, следующую проверку стоит сделать скорее.
func (d *Daemon) periodicCheck(ctx context.Context) (soon bool) {
	d.mu.Lock()
	if d.cfg.Strategy == "" {
		// Первый запуск: до подбора проверять нечего, а долгая проверка без обхода
		// только держала бы занятой кнопку «Начать подбор».
		d.mu.Unlock()
		return false
	}
	down := d.cfg.Enabled && d.proc == nil && d.task == nil && d.baseErr == nil
	inGame := d.antiCheat != "" || d.matchGame != ""
	d.mu.Unlock()
	// Во время игры с античитом обход не поднимаем: запуск застрял бы в драйвере, а если его
	// выключил guardGame — снова заклинил бы интернет. После игры его поднимет afterGame.
	if down && !inGame {
		// Обход должен работать, но не запущен: прошлый запуск не удался. Без повтора служба
		// так и осталась бы без обхода.
		d.log.Info("обход включён, но не работает — запускаю снова")
		if err := d.startEngine(); err != nil {
			d.log.Warn("обход не запущен", "err", err)
			var re *engine.RunError
			if errors.As(err, &re) {
				defer func() { soon = true }() // сбой winws: пробуем снова через пару минут, а не через 15
			}
		}
	}
	// Во время игры полная проверка только шумит в сети: подбор всё равно запрещён, а за самим
	// интернетом следит guardGame.
	if inGame {
		return false
	}

	// Через VPN проверки видят его сеть, а не провайдера: сервисы, которые VPN не пропускает,
	// выглядели бы сломанными, и FI слал бы ложные уведомления. Пока VPN включён, не проверяем.
	if vpn := diag.InternetVPN(); vpn != "" {
		d.noteVPN(vpn)
		return false
	}

	d.mu.Lock()
	prev := d.lastResults
	autoFix := d.cfg.AutoFix && d.proc != nil
	d.mu.Unlock()

	services, err := d.Check(ctx)
	if err != nil {
		if !errors.Is(err, ErrBusy) && ctx.Err() == nil {
			d.log.Warn("проверка не удалась", "err", err)
		}
		return false
	}
	results := d.results()
	quicOnlyNow := d.noteQUIC(results)
	if offline(services) {
		if autoFix {
			d.fixBrokenInternet(ctx)
		}
		return true
	}
	if quicOnlyNow {
		d.mu.Lock()
		pending := d.cfg.QUICAuto && !d.cfg.BrowserQUICOff
		d.mu.Unlock()
		return pending
	}
	if !d.canAutoRecover() {
		return false
	}

	failed := recoveryTargets(results)
	confirmed := confirmedFailures(recoveryTargets(prev), failed)
	if len(confirmed) == 0 {
		// Secondary targets wait for the next regular check. Confirm a primary failure sooner.
		primary := slices.DeleteFunc(failed, func(t probe.Target) bool { return t.Weight < 2 })
		if len(primary) == 0 {
			return false
		}
		d.log.Info("подтверждаю сбой сервиса", "через", confirmDelay)
		if !d.sleep(ctx, confirmDelay) {
			return false
		}
		services, err = d.Check(ctx)
		if err != nil {
			return false
		}
		results = d.results()
		d.noteQUIC(results)
		if offline(services) {
			return true
		}
		confirmed = confirmedFailures(primary, recoveryTargets(results))
	}
	if len(confirmed) == 0 || ctx.Err() != nil || !d.canAutoRecover() {
		return false
	}
	d.mu.Lock()
	quick := len(confirmedFailures(d.fullRecoveryTargets, confirmed)) == 0
	d.mu.Unlock()
	d.log.Info("сбой сервиса подтвердился — подбираю стратегию", "targets", probe.Hosts(confirmed))
	if err := d.startSelect(quick, &autoselect.Recovery{Targets: confirmed, Previous: results}); err != nil {
		d.log.Warn("подбор не запущен", "err", err)
	}
	return false
}

func (d *Daemon) canAutoRecover() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.cfg.AutoFix && d.proc != nil && d.task == nil && time.Since(d.lastSelect) >= autoSelectPause &&
		!time.Now().Before(d.quietUntil)
}

// fixBrokenInternet выясняет, не стратегия ли ломает интернет: выключает обход и проверяет
// контрольный сайт. Открылся без обхода — стратегия негодная, и подбор начинается заново.
func (d *Daemon) fixBrokenInternet(ctx context.Context) {
	d.log.Info("контрольные сайты не отвечают — перепроверю", "через", confirmDelay)
	if !d.sleep(ctx, confirmDelay) {
		return
	}
	services, err := d.Check(ctx)
	if err != nil || !offline(services) {
		return
	}
	d.mu.Lock()
	vpn, strategy, running := d.vpn, d.cfg.Strategy, d.cfg.AutoFix && d.proc != nil && d.task == nil
	d.mu.Unlock()
	if vpn != "" || !running || restartAllowed() != nil {
		return
	}

	d.stopEngine()
	if !d.referenceOK(ctx) {
		d.log.Info("связи нет и без обхода — дело не в стратегии, ждём интернет")
		if err := d.startEngine(); err != nil {
			d.log.Warn("обход не запущен", "err", err)
		}
		return
	}
	d.log.Warn("стратегия ломает интернет: без обхода сайты открываются — подбираю другую", "strategy", strategy)
	d.mu.Lock()
	d.cfg.Ranking = slices.DeleteFunc(d.cfg.Ranking, func(s string) bool { return s == strategy })
	d.mu.Unlock()
	if err := d.startSelect(false, nil); err != nil {
		d.log.Warn("подбор не запущен", "err", err)
		d.startEngine()
		return
	}
	d.mu.Lock()
	d.selectNote = "Стратегия " + strategyLabel(strategy) + " ломала интернет у вашего провайдера — FI подбирает другую."
	d.mu.Unlock()
}

// referenceOK checks whether either control responds.
func (d *Daemon) referenceOK(ctx context.Context) bool {
	return !probe.ReferencesOffline(d.prober.Run(ctx, probe.ReferenceTargets()))
}

// sleep ждёт d или отмены ctx; false — отменено.
func (d *Daemon) sleep(ctx context.Context, wait time.Duration) bool {
	select {
	case <-time.After(wait):
		return true
	case <-ctx.Done():
		return false
	}
}

// StartAutoSelect запускает полный подбор стратегии в фоне; ход виден в Status().Task.
func (d *Daemon) StartAutoSelect() error { return d.startSelect(false, nil) }

// selectFinalists — сколько лидеров отбора проверять полностью при полном подборе.
const selectFinalists = 4

// startSelect запускает подбор. Быстрый (quick) проверяет только текущую стратегию и лидеров
// прошлого полного подбора — интернет прерывается на минуту, а не на несколько. Если лидеров
// не запомнено, подбор полный.
func (d *Daemon) startSelect(quick bool, recovery *autoselect.Recovery) error {
	// Через VPN все стратегии выглядят рабочими: подбор выбрал бы наугад и мог оставить такую,
	// что без VPN ломает весь интернет.
	if vpn := diag.InternetVPN(); vpn != "" {
		return fmt.Errorf("%w (%s): через него все стратегии выглядят рабочими, и подбор выбрал бы наугад. Выключите VPN и запустите подбор снова", errVPN, vpn)
	}
	// Подбор перезапускает winws на каждой стратегии, а при загруженном античите WinDivert
	// после этого не регистрируется до перезагрузки.
	if err := restartAllowed(); err != nil {
		return err
	}
	task := &Task{Kind: "select", Title: "Подбор стратегии"}
	if !d.beginTask(task) && !(d.preemptCheck() && d.beginTask(task)) {
		return ErrBusy
	}
	d.mu.Lock()
	if d.baseErr != nil {
		err := d.baseErr
		d.mu.Unlock()
		d.endTask()
		return err
	}
	ctx, cancel := context.WithCancel(d.runCtx)
	strategies, current := d.strategies, d.cfg.Strategy
	if quick {
		if set := quickSet(d.strategies, d.cfg.Ranking, current); len(set) > 1 {
			strategies = set
			d.task.Title, d.task.Quick = "Быстрый подбор стратегии", true
		} else {
			quick = false
		}
	}
	opts := autoselect.Options{
		BaseDir:  d.cfg.BaseDir,
		GameMode: d.cfg.GameMode,
		Games:    d.cfg.Games,
		Ipset:    d.cfg.Ipset,
		Targets:  d.selectTargetsLocked(),
		Prober:   d.prober,
		// Полный подбор — в два этапа: короткий отбор всех стратегий и полная проверка лидеров.
		Finalists: selectFinalists,
		Heal:      healWinDivert,
		// Подбор не дольше нужного: первая стратегия, прошедшая все проверки, и есть лучшая.
		StopWhenPerfect: true,
		OnStart: func(i, total int, name string) {
			d.progress(i, total, name)
			if vpn := diag.InternetVPN(); vpn != "" && ctx.Err() == nil {
				d.log.Warn("во время подбора включился VPN — подбор прерван", "adapter", vpn)
				d.mu.Lock()
				d.selectNote = "Подбор прерван: включился VPN (" + vpn + "). Выключите его и запустите подбор снова."
				d.mu.Unlock()
				cancel()
			}
		},
	}
	if recovery != nil {
		opts.RecoveryTargets = recovery.Targets
	}
	d.task.Total = len(strategies) + 1
	d.selectNote = ""
	d.cancelTask = cancel
	d.lastSelect = time.Now()
	d.tasks.Add(1)
	d.mu.Unlock()

	go func() {
		defer d.tasks.Done()
		defer cancel()
		// Узел YouTube узнаём до остановки движка: без обхода redirector может не отвечать.
		opts.Targets = probe.WithYouTubeFallback(probe.WithYouTubeNode(opts.Targets, d.youtubeNode(ctx)), d.youtubeFallback(ctx))
		// Стратегии проверяются по очереди, каждая со своим движком: текущий мешал бы.
		d.stopEngine()
		if others, err := engine.Conflicts(); err == nil && len(others) > 0 {
			d.finishAutoSelect(ctx, nil, fmt.Errorf("работает другой обход (%s)", strings.Join(others, ", ")), quick, current, recovery)
			return
		}
		runs, err := autoselect.Run(ctx, opts, strategies)
		d.finishAutoSelect(ctx, runs, err, quick, current, recovery)
	}()
	return nil
}

func (d *Daemon) finishAutoSelect(ctx context.Context, runs []selector.Run, err error, quick bool, current string, recovery *autoselect.Recovery) {
	d.mu.Lock()
	switch {
	case err != nil:
		d.engineErr = "подбор не удался: " + err.Error()
		d.log.Error("подбор не удался", "err", err)
	case ctx.Err() != nil:
		d.log.Info("подбор отменён")
	default:
		var choice autoselect.Choice
		var ok bool
		if recovery == nil {
			choice, ok = autoselect.Pick(runs)
		} else {
			choice, ok = autoselect.PickRecovery(runs, current, *recovery)
			d.fullRecoveryTargets = nil
			if quick && !ok {
				d.fullRecoveryTargets = slices.Clone(recovery.Targets)
			}
		}
		if len(choice.Broken) > 0 {
			d.log.Info("стратегии ломают интернет — не выбираются", "strategies", strings.Join(choice.Broken, ", "))
			d.cfg.Ranking = slices.DeleteFunc(d.cfg.Ranking, func(s string) bool { return slices.Contains(choice.Broken, s) })
		}
		switch {
		case recovery != nil && !ok:
			d.selectNote = "Подбор не нашёл стратегию, которая восстановила бы проблемные сервисы. FI оставил текущую."
			if quick {
				d.selectNote += " Если сбой повторится после паузы, FI проверит весь набор."
			}
			d.log.Info("автоподбор не смог восстановить подтверждённый сбой", "strategy", current)
			d.quietUntil = time.Now().Add(quietAfterUseless)
		case !ok:
			d.engineErr = "ни одна стратегия не запустилась"
		default:
			d.cfg.Strategy = choice.Best.Strategy
			if !quick && recovery == nil { // Keep the general ranking after a targeted repair.
				d.cfg.Ranking = choice.Ranking
			}
			score, maxScore, _ := choice.Best.Total()
			d.log.Info("стратегия подобрана", "strategy", d.cfg.Strategy, "quick", quick, "score", score, "max", maxScore, "needed", choice.Needed)
			if err := d.saveLocked(); err != nil {
				d.log.Error("настройки не сохранены", "err", err)
			}
		}
	}
	d.task, d.cancelTask = &Task{Kind: "check", Title: "Проверка сервисов"}, nil
	enabled, runCtx := d.cfg.Enabled, d.runCtx
	d.mu.Unlock()

	if enabled {
		if err := d.startEngine(); err != nil {
			d.log.Warn("обход не запущен", "err", err)
		}
	}
	if _, err := d.check(runCtx); err != nil && runCtx.Err() == nil {
		d.log.Warn("проверка после подбора не удалась", "err", err)
	}
	d.endTask()
}
