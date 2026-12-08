// Package config хранит настройки FI.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"

	"fi/internal/lists"
)

// Duration — time.Duration, в JSON записывается строкой вида "15m".
type Duration time.Duration

func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

// Site — сайт, добавленный пользователем в список обхода.
type Site struct {
	Host   string    `json:"host"`
	Added  time.Time `json:"added"`
	Note   string    `json:"note,omitempty"`   // что было не так, когда добавляли
	Parent string    `json:"parent,omitempty"` // домен добавлен вместе с этим сайтом: с него тот грузит музыку, видео, картинки
}

type Config struct {
	Enabled    bool            `json:"enabled"`
	BaseDir    string          `json:"base_dir"`        // установленный набор стратегий
	Strategy   string          `json:"strategy"`        // выбранная стратегия; пусто — ещё не подобрана
	GameMode   string          `json:"game_mode"`       // off, match, games, tcp, udp, all
	Games      []string        `json:"games,omitempty"` // игры для режима games
	Ipset      lists.IpsetMode `json:"ipset"`
	AutoFix    bool            `json:"auto_fix"`          // подбирать стратегию заново, если сервис перестал работать
	Ranking    []string        `json:"ranking,omitempty"` // лидеры последнего полного подбора, лучший первый
	AutoUpdate bool            `json:"auto_update"`       // раз в сутки ставить новый набор стратегий
	AppUpdate  bool            `json:"app_auto_update"`   // ставить новые версии самого FI
	CheckEvery Duration        `json:"check_every"`
	Sites      []Site          `json:"sites"`
	Telegram   Telegram        `json:"telegram"`
	// ViaWorker — сайты, которые идут через Cloudflare Worker: их закрыли для России сами
	// сервисы («Not available in your country»), и нужен не российский IP.
	ViaWorker []string `json:"via_worker,omitempty"`
	// ViaWorkerBrowsers — пускать сайты через воркер и в браузерах: для этого FI ставит в Windows
	// сценарий настройки прокси. Только по явному согласию: это видно в параметрах Windows.
	ViaWorkerBrowsers bool `json:"via_worker_browsers,omitempty"`
	// YouTubeViaWorker — видеосерверы YouTube идут через FI: напрямую, а через воркер — когда
	// провайдер закрыл адрес сервера Google (свежие ролики). Включает и сценарий прокси в браузерах.
	YouTubeViaWorker bool `json:"youtube_via_worker,omitempty"`
	// BrowserQUICOff — FI запретил браузерам QUIC (YouTube идёт по TCP); QUICAuto — FI может
	// сделать это сам, когда QUIC у YouTube не проходит, а стратегии этого не лечат.
	BrowserQUICOff bool `json:"browser_quic_off,omitempty"`
	QUICAuto       bool `json:"quic_auto"`
	// PublicDNS — FI переключил обычный адаптер на публичный DNS, потому что DNS роутера молчал.
	PublicDNS bool `json:"public_dns,omitempty"`
	// PausedUntil — обход на паузе: в это время он включится сам.
	PausedUntil time.Time `json:"paused_until,omitzero"`
	// Apps — программы, которые человек запускает из FI через Cloudflare: всё, что такая
	// программа открывает, идёт через воркер (локальный прокси на порту Telegram.Port+2).
	Apps []App `json:"apps,omitempty"`
}

// App — программа для запуска через Cloudflare.
type App struct {
	Path string `json:"path"` // файл .exe
	Name string `json:"name"` // как показывать в окне
}

// Telegram — встроенный прокси для Telegram Desktop.
type Telegram struct {
	Enabled       bool     `json:"enabled"`
	Port          int      `json:"port"`
	Secret        string   `json:"secret"`           // 32 шестнадцатеричных символа; создаётся при первом запуске
	Worker        string   `json:"worker,omitempty"` // домен Cloudflare Worker: путь в Telegram, если его адреса закрыты по IP
	WorkerBackups []string `json:"worker_backups,omitempty"`
	// SharedCF — ходить в Telegram и через общие домены Cloudflare проекта tg-ws-proxy,
	// если прямой путь закрыт.
	SharedCF bool `json:"shared_cf"`
	// MiniApps — пускать сайты Telegram для мини-приложений через локальный прокси FI
	// (порт Port+1), а если их адреса закрыты — через Worker.
	MiniApps bool `json:"mini_apps"`
	// WorkerKey — секрет, который FI вписывает в код воркера: с ним воркер пускает к сайтам
	// «через воркер», без него — только к Telegram. Создаётся при первом запуске.
	WorkerKey string `json:"worker_key,omitempty"`
	// WorkerRegion — где закреплён воркер, созданный мастером (de, nl, us): с этим же
	// закреплением FI обновляет его код.
	WorkerRegion string `json:"worker_region,omitempty"`
}

// DefaultCheckEvery — как часто проверять сервисы. Раньше было 15 минут, и поломка YouTube
// могла ждать починки полчаса; проверка лёгкая, раз в 3 минуты её не видно.
const DefaultCheckEvery = 3 * time.Minute

// oldCheckEvery — прежнее значение по умолчанию: такие настройки переводятся на новое.
const oldCheckEvery = 15 * time.Minute

func Default() Config {
	return Config{
		Enabled:    true,
		GameMode:   "off",
		Ipset:      lists.IpsetNone,
		AutoFix:    true,
		AutoUpdate: true,
		AppUpdate:  true,
		CheckEvery: Duration(DefaultCheckEvery),
		QUICAuto:   true,
		// Порт не 1443, чтобы не спорить с TgWsProxy, если он ещё установлен.
		Telegram: Telegram{Enabled: true, Port: 1453, SharedCF: true},
	}
}

// Load читает настройки; если файла нет — возвращает настройки по умолчанию.
// Отсутствующие в файле поля тоже берутся по умолчанию.
func Load(path string) (Config, error) {
	c := Default()
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(data, &c); err != nil {
		// Служба сразу перезапишет файл настройками по умолчанию — копия сохраняет список
		// сайтов и остальное, чтобы их можно было вернуть руками.
		if werr := os.WriteFile(path+".bad", data, 0o644); werr != nil {
			err = errors.Join(err, werr)
		}
		return Default(), fmt.Errorf("%s (копия — %s.bad): %w", path, path, err)
	}
	if time.Duration(c.CheckEvery) == oldCheckEvery {
		c.CheckEvery = Duration(DefaultCheckEvery)
	}
	c.ViaWorker = slices.DeleteFunc(c.ViaWorker, NotViaWorker)
	return c, nil
}

// notViaWorker — сайты, которые через воркер не пускаются. YouTube не закрыт для России самим
// сервисом, а через воркер видит страну, куда тот выходит (часто Гонконг), и YouTube Music
// пишет «недоступен в вашем регионе». Для свежих роликов есть YouTubeViaWorker: через воркер
// идут только видеосерверы, которые провайдер закрыл.
var notViaWorker = []string{"youtube.com", "youtu.be", "youtube-nocookie.com", "googlevideo.com", "ytimg.com", "ggpht.com", "google.com", "googleapis.com"}

// NotViaWorker — сайт (или его поддомен) нельзя пускать через воркер.
func NotViaWorker(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	return slices.ContainsFunc(notViaWorker, func(d string) bool { return host == d || strings.HasSuffix(host, "."+d) })
}

// Save записывает настройки через временный файл, чтобы сбой не оставил их обрезанными.
func Save(path string, c Config) error {
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// SiteHosts возвращает все адреса для списка обхода: сайты пользователя и домены, добавленные вместе с ними.
func (c Config) SiteHosts() []string {
	hosts := make([]string, len(c.Sites))
	for i, s := range c.Sites {
		hosts[i] = s.Host
	}
	return hosts
}

// MainSites — сайты, которые добавил сам пользователь, без связанных доменов: их и проверяем.
func (c Config) MainSites() []string {
	var hosts []string
	for _, s := range c.Sites {
		if s.Parent == "" {
			hosts = append(hosts, s.Host)
		}
	}
	return hosts
}

// AddSite добавляет сайт; false — сайт уже в списке.
func (c *Config) AddSite(site Site) bool {
	if slices.ContainsFunc(c.Sites, func(s Site) bool { return s.Host == site.Host }) {
		return false
	}
	c.Sites = append(c.Sites, site)
	return true
}

// RemoveSite удаляет сайт вместе с доменами, добавленными ради него; false — такого сайта не было.
func (c *Config) RemoveSite(host string) bool {
	n := len(c.Sites)
	c.Sites = slices.DeleteFunc(c.Sites, func(s Site) bool { return s.Host == host || s.Parent == host })
	return len(c.Sites) != n
}
