// fi — значок в трее и окно FI. Обходом управляет служба fi-service:
// окно показывает её состояние и передаёт команды, поэтому права администратора ему не нужны.
//
// Флаг --hidden запускает без окна — так окно стартует вместе с Windows.
package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
	"github.com/wailsapp/wails/v3/pkg/services/notifications"

	"fi/internal/appupdate"
	"fi/internal/diag"
	"fi/internal/ipc"
	"fi/internal/trayicon"
	"fi/internal/winsvc"
)

//go:embed all:ui
var uiFiles embed.FS

func main() {
	openTrayLog()
	// После обновления новое окно ждёт, пока закроется прежнее, — иначе приняло бы себя за второй экземпляр.
	for _, a := range os.Args[1:] {
		if v, ok := strings.CutPrefix(a, "--wait-pid="); ok {
			if pid, err := strconv.Atoi(v); err == nil {
				waitForProcess(uint32(pid), 15*time.Second)
			}
		}
	}

	// Без WebView2 Wails не создаст окно и только пишет ошибку в журнал — человек видит,
	// что FI «не запускается». Объясняем и предлагаем скачать; при запуске вместе с Windows
	// не мешаем — скажем, когда окно откроют сами.
	if !webView2Installed() {
		log.Print("WebView2 Runtime не найден")
		if !slices.Contains(os.Args[1:], "--hidden") {
			offerWebView2()
		}
		return
	}

	ui, err := fs.Sub(uiFiles, "ui")
	if err != nil {
		log.Fatal(err)
	}
	t := &tray{poke: make(chan struct{}, 1), notified: map[string]time.Time{}}
	if exe, err := os.Executable(); err == nil {
		os.Remove(exe + ".old") // прежняя версия, которую установщик отодвинул при обновлении
		if info, err := os.Stat(exe); err == nil {
			t.exe, t.exeTime = exe, info.ModTime()
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/{method}", t.handleAPI)
	mux.HandleFunc("POST /app/hide", t.handleHide)
	mux.HandleFunc("POST /app/minimize", t.handleMinimize)
	mux.HandleFunc("POST /app/clipboard", t.handleClipboard)
	mux.HandleFunc("POST /app/autostart", t.handleAutostart)
	mux.HandleFunc("POST /app/theme", t.handleTheme)
	mux.HandleFunc("POST /app/release", t.handleRelease)
	mux.HandleFunc("POST /app/worker/copy", t.handleWorkerCopy)
	mux.HandleFunc("POST /app/cloudflare/open", t.handleCloudflareOpen)
	mux.HandleFunc("POST /app/programs/add", t.handleProgramAdd)
	mux.HandleFunc("POST /app/programs/run", t.handleProgramRun)
	mux.HandleFunc("POST /app/telegram/open", t.handleTelegramOpen)
	mux.HandleFunc("POST /app/telegram/copy", t.handleTelegramCopy)
	mux.HandleFunc("POST /app/telegram/clients", t.handleTelegramClients)
	mux.HandleFunc("POST /app/telegram/choose", t.handleTelegramChoose)
	mux.HandleFunc("POST /app/diagnose", t.handleDiagnose)
	mux.HandleFunc("POST /app/report", t.handleReport)
	mux.HandleFunc("POST /app/logs", t.handleLogs)
	mux.HandleFunc("POST /app/sites/export", t.handleSitesExport)
	mux.HandleFunc("POST /app/sites/import", t.handleSitesImport)
	mux.HandleFunc("POST /app/strategy/import", t.handleStrategyImport)
	mux.Handle("/", http.FileServerFS(ui))

	t.notifier = notifications.New()
	t.app = application.New(application.Options{
		Name:        "FI",
		Description: "Обход блокировок и замедлений",
		Services:    []application.Service{application.NewService(t.notifier)},
		Assets: application.AssetOptions{
			Handler: mux,
			Middleware: func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if strings.HasPrefix(r.URL.Path, "/wails") { // рантайм Wails: перетаскивание окна
						next.ServeHTTP(w, r)
						return
					}
					mux.ServeHTTP(w, r)
				})
			},
		},
		Windows: application.WindowsOptions{DisableQuitOnLastWindowClosed: true},
		SingleInstance: &application.SingleInstanceOptions{
			UniqueID:               "fi.tray",
			OnSecondInstanceLaunch: func(application.SecondInstanceData) { t.showWindow() },
		},
	})
	t.notifier.OnNotificationResponse(func(notifications.NotificationResult) { t.showWindow() })

	// Обычное окно: остаётся открытым, пока его не свернут или не уберут в трей,
	// и видно на панели задач, чтобы его не приходилось искать.
	t.window = t.app.Window.NewWithOptions(application.WebviewWindowOptions{
		Name:             "main",
		Title:            "FI",
		Width:            400,
		Height:           640,
		MinWidth:         340,
		MinHeight:        480,
		MaxWidth:         900,
		MaxHeight:        1400,
		Frameless:        true,
		Hidden:           true,
		HideOnEscape:     true,
		BackgroundColour: themeBackgrounds[themeOf(loadTraySettings())],
		URL:              "/",
	})
	t.window.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
		t.window.Hide()
		e.Cancel()
	})

	t.menu = t.app.NewMenu()
	t.menu.Add("Открыть FI").OnClick(func(*application.Context) { t.showWindow() })
	t.menu.Add("Проверить сейчас").OnClick(func(*application.Context) { go t.command("check", nil) })
	t.menu.Add("Добавить сайт из буфера").OnClick(func(*application.Context) { t.addFromClipboard() })
	t.menu.Add("Подключить Telegram").OnClick(func(*application.Context) {
		go func() {
			if err := t.openTelegram(""); err != nil {
				t.toast("Telegram", err.Error())
			}
		}()
	})
	t.pauseItem = t.menu.Add("Приостановить обход").OnClick(func(*application.Context) { go t.toggleEnabled() })
	t.menu.Add("Пауза на 15 минут").OnClick(func(*application.Context) { go t.command("pause", map[string]int{"minutes": 15}) })
	t.menu.Add("Пауза на час").OnClick(func(*application.Context) { go t.command("pause", map[string]int{"minutes": 60}) })
	t.menu.AddSeparator()
	t.menu.Add("Выход").OnClick(func(*application.Context) { t.app.Quit() })

	t.systray = t.app.SystemTray.New()
	t.systray.SetTooltip("FI")
	t.systray.SetIcon(trayicon.PNG(16, trayicon.Off, false))
	t.systray.SetDarkModeIcon(trayicon.PNG(16, trayicon.Off, true))
	t.systray.SetMenu(t.menu)
	t.systray.AttachWindow(t.window).WindowOffset(6)
	t.systray.OnClick(t.showFromTray) // клик по значку всегда выводит окно, а не прячет его

	// Обращаться к окну и трею можно только после старта Wails: до него InvokeSync падает,
	// а слежение начинается сразу и при неотвечающей службе доходит до значка за миллисекунды.
	started := make(chan struct{})
	ready := sync.OnceFunc(func() { close(started) })
	t.app.Event.OnApplicationEvent(events.Common.ApplicationStarted, func(*application.ApplicationEvent) { ready() })
	go func() {
		<-started
		t.watch(!slices.Contains(os.Args[1:], "--hidden"))
	}()

	if err := t.app.Run(); err != nil {
		log.Fatal(err)
	}
}

type tray struct {
	app       *application.App
	window    *application.WebviewWindow
	systray   *application.SystemTray
	menu      *application.Menu
	pauseItem *application.MenuItem
	notifier  *notifications.NotificationService
	poke      chan struct{}
	notified  map[string]time.Time // только из watch
	alerts    serviceAlerts        // только из watch
	pacErr    string               // только из watch: последняя ошибка системного PAC, чтобы не повторять в журнале
	pac       winsvc.PACWatch      // только из watch: что случалось со сценарием прокси FI
	// cutsNotified — когда последний раз уведомляли об обрывах Cloudflare; только из watch.
	cutsNotified time.Time
	exe          string // свой файл: если установщик его заменил, окно перезапускается
	exeTime      time.Time

	mu           sync.Mutex
	enabled      bool
	enabledKnown bool
}

// status — поля статуса службы, которые нужны значку, меню и уведомлениям.
type status struct {
	Enabled   bool   `json:"enabled"`
	Running   bool   `json:"running"`
	Paused    string `json:"paused_until"`
	AutoFix   bool   `json:"auto_fix"`
	Strategy  string `json:"strategy"`
	Error     string `json:"error"`
	VPN       string `json:"vpn"`
	CheckedAt string `json:"checked_at"`
	Base      struct {
		Version string `json:"version"`
	} `json:"base"`
	App struct {
		Latest          string `json:"latest"`
		UpdateAvailable bool   `json:"update_available"`
		Configured      bool   `json:"configured"`
	} `json:"app"`
	Telegram struct {
		SitesPAC string `json:"sites_pac"`
		Worker   string `json:"worker"`
	} `json:"telegram"`
	// Cloudflare — расход бесплатного тарифа воркера: о лимите и обрывах человек должен узнать
	// сам, а не гадать, почему перестало работать.
	Cloudflare struct {
		Requests     int       `json:"requests"`
		Limit        int       `json:"limit"`
		LimitedUntil time.Time `json:"limited_until"`
		ResetAt      time.Time `json:"reset_at"`
		Cuts         int       `json:"cuts"`
		Setup        *struct {
			Busy   bool `json:"busy"`
			Done   bool `json:"done"`
			Update bool `json:"update"`
		} `json:"setup"`
	} `json:"cloudflare"`
	AntiCheat string `json:"anti_cheat"`
	QUICOff   bool   `json:"browser_quic_off"`
	Task      *struct {
		Kind string `json:"kind"`
	} `json:"task"`
	Services []serviceInfo `json:"services"`
}

type serviceInfo struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	State string `json:"state"`
}

func (st *status) selecting() bool { return st.Task != nil && st.Task.Kind == "select" }

func (t *tray) call(ctx context.Context, method string, params, result any) error {
	conn, err := ipc.Dial(ctx)
	if err != nil {
		return err
	}
	return ipc.Call(ctx, conn, method, params, result)
}

// command выполняет команду из меню и сразу обновляет значок.
func (t *tray) command(method string, params any) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := t.call(ctx, method, params, nil); err != nil {
		log.Printf("%s: %v", method, err)
	}
	t.refreshSoon()
}

func (t *tray) refreshSoon() {
	select {
	case t.poke <- struct{}{}:
	default:
	}
}

func (t *tray) toggleEnabled() {
	t.mu.Lock()
	on := !t.enabled
	t.mu.Unlock()
	t.command("set_enabled", map[string]bool{"on": on})
}

// showWindow выводит окно на передний план по центру экрана — так его открывают из «Пуска»,
// с рабочего стола, из меню и по уведомлению.
func (t *tray) showWindow() { t.show(false) }

// showFromTray выводит окно у значка в трее: когда его зовут оттуда, там его и ждут.
func (t *tray) showFromTray() { t.show(true) }

func (t *tray) show(atTray bool) {
	application.InvokeAsync(func() {
		switch {
		case t.window.IsMinimised():
			t.window.Restore()
		case !t.window.IsVisible():
			if atTray {
				if !placeAtTray(t.window.NativeWindow()) {
					t.systray.ShowWindow() // запасной путь: расстановка Wails
				}
			} else {
				t.window.Center()
			}
		}
		roundCorners(t.window.NativeWindow())
		t.window.Show()
		t.window.Focus()
	})
}

func (t *tray) addFromClipboard() {
	text, _ := application.InvokeSyncWithResultAndOther(t.app.Clipboard.Text)
	t.showWindow()
	if text = strings.TrimSpace(text); text == "" {
		return
	}
	arg, _ := json.Marshal(text) // строка JSON — безопасный литерал для JS
	t.window.ExecJS("window.fi && window.fi.addSite(" + string(arg) + ")")
}

// watch держит значок, подсказку и меню в соответствии со статусом службы
// и сообщает уведомлениями о поломках и починке.
func (t *tray) watch(showOnStart bool) {
	// Сбой слежения не должен уносить с собой значок в трее и окно.
	defer func() {
		if r := recover(); r != nil {
			log.Printf("слежение за состоянием остановлено: %v", r)
		}
	}()
	if showOnStart {
		time.AfterFunc(700*time.Millisecond, t.showWindow)
	}
	var prev *status
	last, lastTip := trayicon.State(-1), ""
	for {
		if t.restartIfUpdated() {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		st := &status{}
		err := t.call(ctx, "status", nil, st)
		cancel()
		if err != nil {
			st = nil
		}

		state, tip := trayState(st, err)
		if state != last {
			t.setIcon(state)
			last = state
		}
		if tip != lastTip {
			application.InvokeSync(func() { t.systray.SetTooltip(tip) })
			lastTip = tip
		}
		t.setPauseLabel(st != nil && st.Enabled)
		if st != nil {
			t.syncSitesPAC(st.Telegram.SitesPAC)
		}
		t.notifyChanges(prev, st)
		prev = st

		select {
		case <-t.poke:
		case <-time.After(3 * time.Second):
		}
	}
}

// notifyChanges сравнивает два статуса подряд: закончился подбор, сервис сломался или ожил.
func (t *tray) notifyChanges(prev, cur *status) {
	if prev == nil || cur == nil {
		return
	}
	detailed := loadTraySettings().AllNotices
	if detailed && prev.Base.Version != "" && cur.Base.Version != "" && prev.Base.Version != cur.Base.Version {
		t.notify("Набор стратегий обновлён", "Версия "+cur.Base.Version+". Выбранная стратегия сохранена, если она осталась в наборе.")
	}
	if detailed && cur.QUICOff && !prev.QUICOff {
		t.notify("QUIC в браузерах выключен", "YouTube пойдёт по TCP, который обход держит надёжнее. Перезапустите браузер.")
	}
	if detailed && cur.AntiCheat != "" && prev.AntiCheat == "" {
		t.notify("Игра с античитом "+cur.AntiCheat, "Обход работает, но FI не будет перезапускать его до выхода из игры.")
	}
	if cur.AntiCheat != "" && prev.AntiCheat != "" && prev.Running && !cur.Running && cur.Enabled {
		t.notify("Обход выключен до конца игры", "Античит заклинил драйвер обхода, и интернет вставал. Без обхода он работает, а после игры FI включит обход сам.")
	}
	if detailed && prev.Paused != "" && cur.Paused == "" && cur.Enabled {
		t.notify("Обход снова включён", "Пауза закончилась.")
	}
	t.notifyCloudflare(prev, cur, detailed)
	if detailed && cur.App.UpdateAvailable && !cur.App.Configured && cur.App.Latest != prev.App.Latest {
		t.notify("Вышла FI "+cur.App.Latest, "Откройте FI → Настройки, чтобы скачать новую версию.")
	}
	if prev.selecting() && !cur.selecting() {
		if detailed && cur.Error == "" && cur.Strategy != "" {
			t.notify("Стратегия подобрана", "Обход работает на "+strategyLabel(cur.Strategy)+".")
		}
		return
	}
	// Сравнивать сервисы имеет смысл только после новой проверки при включённом обходе.
	// Через VPN проверки видят сеть VPN, а не провайдера, — о поломках обхода они не говорят.
	if cur.CheckedAt == prev.CheckedAt || !cur.Enabled || cur.selecting() || cur.VPN != "" {
		return
	}
	var down, recovered []string
	for _, a := range t.alerts.update(cur.Services) {
		if a.broken {
			down = append(down, a.title)
		} else {
			recovered = append(recovered, a.title)
		}
	}
	if len(down) != 0 {
		body := strings.Join(down, ", ") + ". Откройте FI, чтобы проверить связь."
		if cur.AutoFix {
			body = strings.Join(down, ", ") + ". FI проверит текущую стратегию."
		}
		t.notify("Проблемы с подключением", body)
	}
	if detailed && len(down) == 0 && len(recovered) != 0 {
		t.notify("Связь восстановлена", strings.Join(recovered, ", "))
	}
}

// notifyCloudflare сообщает о расходе бесплатного тарифа воркера: лимит на исходе, лимит
// исчерпан, Cloudflare обрывает загрузки, воркер обновился сам.
func (t *tray) notifyCloudflare(prev, cur *status, detailed bool) {
	if cur.Telegram.Worker == "" {
		return
	}
	for _, n := range cloudflareNotices(prev, cur) {
		if !detailed && n[0] != workerLimitTitle {
			continue
		}
		if n[0] == cutsTitle {
			// Счёт обрывов идёт за десять минут и при вялых обрывах колеблется у порога: без
			// паузы уведомление всплывало бы снова и снова.
			if time.Since(t.cutsNotified) < cutsNotifyEvery {
				continue
			}
			t.cutsNotified = time.Now()
		}
		t.notify(n[0], n[1])
	}
}

const (
	// cutsToNotify — после стольких обрывов за десять минут это уже не случайность.
	cutsToNotify     = 5
	cutsTitle        = "Cloudflare обрывает загрузки"
	workerLimitTitle = "Суточный лимит Cloudflare исчерпан"
	cutsNotifyEvery  = time.Hour
)

// cloudflareNotices — уведомления о воркере при переходе от prev к cur: заголовок и текст.
func cloudflareNotices(prev, cur *status) [][2]string {
	var out [][2]string
	p, c := prev.Cloudflare, cur.Cloudflare
	clock := func(at time.Time) string { return at.Local().Format("15:04") }
	switch {
	case p.LimitedUntil.IsZero() && !c.LimitedUntil.IsZero():
		out = append(out, [2]string{workerLimitTitle,
			"Воркер снова заработает в " + clock(c.LimitedUntil) + ". Telegram идёт запасным путём; сайты через воркер и закрытые ролики YouTube до тех пор не откроются."})
	case c.Limit > 0 && c.LimitedUntil.IsZero() && p.Requests*5 < p.Limit*4 && c.Requests*5 >= c.Limit*4:
		out = append(out, [2]string{"Израсходовано 80% лимита Cloudflare",
			"Telegram переходит на запасной путь, чтобы запросов хватило сайтам и видео. Счётчик обнулится в " + clock(c.ResetAt) + "."})
	}
	if p.Cuts < cutsToNotify && c.Cuts >= cutsToNotify {
		out = append(out, [2]string{cutsTitle,
			"Бесплатному воркеру не хватает процессорного времени на долгое видео и большие файлы. Переписка и сайты идут как прежде."})
	}
	if p.Setup != nil && p.Setup.Busy && p.Setup.Update && c.Setup != nil && c.Setup.Done {
		out = append(out, [2]string{"Воркер Cloudflare обновлён", "FI загрузил в ваш аккаунт новый код воркера."})
	}
	return out
}

// serviceAlerts решает, о чём уведомлять. Поломка считается настоящей, только если её
// подтвердила и следующая проверка (служба перепроверяет через минуту): одиночные сбои
// бывают от сети и уведомлений не стоят. «Снова работает» — только после уведомления о поломке.
type serviceAlerts struct {
	last    map[string]string // состояние сервиса при прошлой проверке
	pending map[string]bool   // сломался на прошлой проверке, ждём подтверждения
	down    map[string]bool   // о поломке уже сообщили
}

type alert struct {
	title  string
	broken bool
}

func (a *serviceAlerts) update(services []serviceInfo) []alert {
	if a.last == nil {
		a.last, a.pending, a.down = map[string]string{}, map[string]bool{}, map[string]bool{}
	}
	var out []alert
	for _, s := range services {
		broken := s.State == "fail" || s.State == "partial"
		before, known := a.last[s.ID]
		a.last[s.ID] = s.State
		switch {
		case !known:
		case broken && a.pending[s.ID]:
			delete(a.pending, s.ID)
			a.down[s.ID] = true
			out = append(out, alert{title: s.Title, broken: true})
		case broken && before == "ok":
			a.pending[s.ID] = true
		case s.State == "ok":
			delete(a.pending, s.ID)
			if a.down[s.ID] {
				delete(a.down, s.ID)
				out = append(out, alert{title: s.Title})
			}
		}
	}
	return out
}

func (t *tray) notify(title, body string) {
	if last, ok := t.notified[title]; ok && time.Since(last) < 10*time.Minute {
		return // одно и то же не чаще раза в 10 минут
	}
	t.notified[title] = time.Now()
	t.toast(title, body)
}

// toast показывает уведомление Windows сразу, без проверки на повторы.
func (t *tray) toast(title, body string) {
	err := t.notifier.SendNotification(notifications.NotificationOptions{
		ID:    fmt.Sprintf("fi-%d", time.Now().UnixNano()),
		Title: title,
		Body:  body,
	})
	if err != nil {
		log.Printf("уведомление: %v", err)
	}
}

// restartIfUpdated перезапускает окно на новую версию, если установщик обновления заменил fi.exe.
func (t *tray) restartIfUpdated() bool {
	if t.exe == "" {
		return false
	}
	info, err := os.Stat(t.exe)
	if err != nil || info.ModTime().Equal(t.exeTime) {
		return false // файла нет — установщик как раз подменяет его; проверим в следующий раз
	}
	t.exeTime = info.ModTime()
	args := []string{"--wait-pid=" + strconv.Itoa(os.Getpid())}
	if !application.InvokeSyncWithResult(t.window.IsVisible) {
		args = append(args, "--hidden")
	}
	if err := exec.Command(t.exe, args...).Start(); err != nil {
		log.Printf("перезапуск после обновления: %v", err)
		return false
	}
	t.app.Quit()
	return true
}

var generalName = regexp.MustCompile(`^general\s*\((.+)\)$`)

// strategyLabel: «general (ALT4)» → «ALT4».
func strategyLabel(name string) string {
	if m := generalName.FindStringSubmatch(name); m != nil {
		return m[1]
	}
	return name
}

func (t *tray) setIcon(state trayicon.State) {
	size := trayicon.FrameSize(trayIconSize())
	light, dark := trayicon.PNG(size, state, false), trayicon.PNG(size, state, true)
	application.InvokeSync(func() {
		t.systray.SetIcon(light)
		t.systray.SetDarkModeIcon(dark)
	})
}

func (t *tray) setPauseLabel(enabled bool) {
	t.mu.Lock()
	changed := !t.enabledKnown || t.enabled != enabled
	t.enabled, t.enabledKnown = enabled, true
	t.mu.Unlock()
	if !changed {
		return
	}
	label := "Включить обход"
	if enabled {
		label = "Приостановить обход"
	}
	application.InvokeSync(func() {
		t.pauseItem.SetLabel(label)
		t.menu.Update()
	})
}

// trayState выбирает состояние значка и подсказку по статусу службы.
func trayState(st *status, err error) (trayicon.State, string) {
	switch {
	case err != nil || st == nil:
		return trayicon.Off, "FI — служба не запущена"
	case st.selecting():
		return trayicon.Selecting, "FI — подбор стратегии"
	case st.Task != nil && st.Task.Kind == "app":
		return trayicon.Selecting, "FI — обновление"
	case st.Task != nil && st.Task.Kind == "base":
		return trayicon.Selecting, "FI — обновление набора стратегий"
	case !st.Enabled:
		return trayicon.Paused, "FI — обход выключен"
	case st.Error != "":
		return trayicon.Failure, tooltip("FI — " + st.Error)
	}
	state := trayicon.Active
	var broken []string
	for _, s := range st.Services {
		switch s.State {
		case "fail":
			state = trayicon.Failure
			broken = append(broken, s.Title)
		case "partial", "slow", "unknown":
			if state != trayicon.Failure {
				state = trayicon.Attention
			}
			broken = append(broken, s.Title)
		}
	}
	if len(broken) > 0 {
		return state, tooltip("FI — с перебоями: " + strings.Join(broken, ", "))
	}
	return trayicon.Active, "FI — обход работает"
}

// tooltip укладывает подсказку в предел Windows (127 символов).
func tooltip(s string) string {
	if r := []rune(s); len(r) > 120 {
		return string(r[:119]) + "…"
	}
	return s
}

// ─── HTTP для окна ────────────────────────────────────────────────────────

func (t *tray) handleAPI(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<16))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	var params json.RawMessage
	if len(body) > 0 {
		params = body
	}

	ctx, cancel := context.WithTimeout(r.Context(), 100*time.Second)
	defer cancel()
	var result json.RawMessage
	err = t.call(ctx, r.PathValue("method"), params, &result)

	var remote *ipc.RemoteError
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, map[string]json.RawMessage{"result": result})
	case errors.As(err, &remote):
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": remote.Message})
	default:
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Служба FI не отвечает", "code": "service_unavailable"})
	}
	if r.PathValue("method") != "status" {
		t.refreshSoon()
	}
}

// handleRelease открывает в браузере страницу последней версии FI на GitHub.
func (t *tray) handleRelease(w http.ResponseWriter, _ *http.Request) {
	if err := t.app.Browser.OpenURL(appupdate.ReleasesPage()); err != nil {
		writeJSON(w, http.StatusOK, map[string]string{"error": "Не удалось открыть браузер: " + err.Error()})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (t *tray) handleHide(w http.ResponseWriter, _ *http.Request) {
	application.InvokeAsync(func() { t.window.Hide() })
	w.WriteHeader(http.StatusNoContent)
}

func (t *tray) handleMinimize(w http.ResponseWriter, _ *http.Request) {
	application.InvokeAsync(func() { t.window.Minimise() })
	w.WriteHeader(http.StatusNoContent)
}

func (t *tray) handleClipboard(w http.ResponseWriter, _ *http.Request) {
	text, _ := application.InvokeSyncWithResultAndOther(t.app.Clipboard.Text)
	writeJSON(w, http.StatusOK, map[string]string{"text": text})
}

// handleAutostart без тела сообщает, запускается ли окно вместе с Windows;
// с телом {"on": true|false} — включает или выключает автозапуск.
func (t *tray) handleAutostart(w http.ResponseWriter, r *http.Request) {
	var req struct {
		On *bool `json:"on"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1024)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	var err error
	switch {
	case req.On == nil:
	case *req.On:
		err = t.app.Autostart.EnableWithOptions(application.AutostartOptions{Arguments: []string{"--hidden"}})
	default:
		err = t.app.Autostart.Disable()
	}
	enabled, statusErr := t.app.Autostart.IsEnabled()
	resp := map[string]any{"enabled": enabled}
	if err = errors.Join(err, statusErr); err != nil {
		resp["error"] = "Не удалось изменить автозапуск: " + err.Error()
	}
	writeJSON(w, http.StatusOK, resp)
}

// telegramLink берёт у службы ссылку tg://proxy.
func (t *tray) telegramLink() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var st struct {
		Telegram struct {
			Enabled bool   `json:"enabled"`
			Link    string `json:"link"`
		} `json:"telegram"`
	}
	if err := t.call(ctx, "status", nil, &st); err != nil {
		return "", errors.New("служба FI не отвечает")
	}
	if !st.Telegram.Enabled || !strings.HasPrefix(st.Telegram.Link, "tg://proxy?") {
		return "", errors.New("прокси для Telegram выключен — включите его в настройках")
	}
	return st.Telegram.Link, nil
}

// openTelegram открывает ссылку прокси в клиенте Telegram, и тот сам предложит включить прокси.
// path — выбранный клиент; пусто — последний выбранный, найденный на компьютере или тот,
// что Windows открывает для ссылок tg://.
func (t *tray) openTelegram(path string) error {
	link, err := t.telegramLink()
	if err != nil {
		return err
	}
	if path == "" {
		path = loadTraySettings().TelegramClient
	}
	if path == "" {
		if clients := findTelegramClients(); len(clients) > 0 {
			path = clients[0].Path // первыми идут запущенные
		}
	}
	if path != "" {
		if err := openInClient(path, link); err == nil {
			s := loadTraySettings()
			s.TelegramClient = path
			saveTraySettings(s)
			return nil
		}
	}
	if err := t.app.Browser.OpenURL(link); err != nil {
		return fmt.Errorf("не удалось открыть Telegram — установлен ли Telegram Desktop? (%w)", err)
	}
	return nil
}

func (t *tray) handleTelegramOpen(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req)
	resp := map[string]string{}
	if err := t.openTelegram(req.Path); err != nil {
		resp["error"] = err.Error()
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleTelegramClients — клиенты Telegram, найденные на компьютере, и последний выбранный.
func (t *tray) handleTelegramClients(w http.ResponseWriter, _ *http.Request) {
	s := loadTraySettings()
	writeJSON(w, http.StatusOK, map[string]any{"clients": findTelegramClients(s.TelegramClient), "preferred": s.TelegramClient})
}

// handleTelegramChoose даёт выбрать клиент Telegram вручную и сразу открывает в нём ссылку прокси.
func (t *tray) handleTelegramChoose(w http.ResponseWriter, _ *http.Request) {
	path, err := t.app.Dialog.OpenFile().
		SetTitle("Выберите программу Telegram (например, AyuGram.exe)").
		AddFilter("Программы", "*.exe").
		CanChooseFiles(true).
		AttachToWindow(t.window).
		PromptForSingleSelection()
	resp := map[string]string{}
	switch {
	case err != nil:
		resp["error"] = err.Error()
	case path == "":
		// окно выбора закрыли
	default:
		if err := t.openTelegram(path); err != nil {
			resp["error"] = err.Error()
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (t *tray) handleTelegramCopy(w http.ResponseWriter, _ *http.Request) {
	resp := map[string]string{}
	link, err := t.telegramLink()
	if err == nil && !application.InvokeSyncWithResult(func() bool { return t.app.Clipboard.SetText(link) }) {
		err = errors.New("не удалось скопировать ссылку")
	}
	if err != nil {
		resp["error"] = err.Error()
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleWorkerCopy копирует код Cloudflare Worker с ключом этого FI: его вставляют в воркер.
func (t *tray) handleWorkerCopy(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	var res struct {
		Code string `json:"code"`
	}
	err := t.call(ctx, "worker_code", nil, &res)
	if err == nil && (res.Code == "" || !application.InvokeSyncWithResult(func() bool { return t.app.Clipboard.SetText(res.Code) })) {
		err = errors.New("не удалось скопировать код воркера")
	}
	resp := map[string]string{}
	if err != nil {
		resp["error"] = err.Error()
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleDiagnose берёт диагностику у службы и дополняет её настройками пользователя (прокси):
// служба работает от имени системы и их не видит.
func (t *tray) handleDiagnose(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	var report diag.Report
	err := t.call(ctx, "diagnose", nil, &report)
	var remote *ipc.RemoteError
	switch {
	case errors.As(err, &remote):
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": remote.Message})
		return
	case err != nil:
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Служба FI не отвечает", "code": "service_unavailable"})
		return
	}
	report.Findings = append(report.Findings, diag.EvaluateUser(diag.CollectUser())...)
	writeJSON(w, http.StatusOK, map[string]any{"result": report})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}
