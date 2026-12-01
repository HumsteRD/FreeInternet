package probe

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// Discord documents this public animated emoji. It is large enough to expose
// a download stalling around 16–20 KiB, and both CDN hosts serve it.
const discordImagePath = "/emojis/392938283556143104.gif?size=128"

// Both external image proxy hosts can serve this public default avatar.
const discordPreviewPath = "/external/2dZVVL6feMSM7lxfFkKVW__LToSOzmToSEmocJV5vcA/https/cdn.discordapp.com/embed/avatars/0.png"

const ReferenceGroup = "reference"

// ReferenceTargets probe separate networks so one failing provider does not imply a connection outage.
func ReferenceTargets() []Target {
	return []Target{
		{Name: "Google (контроль)", Group: ReferenceGroup, Kind: KindPage, Host: "www.google.com", Weight: 1},
		{Name: "Яндекс (контроль)", Group: ReferenceGroup, Kind: KindPage, Host: "ya.ru", Path: "/robots.txt", Weight: 1},
	}
}

// ReferencesOffline reports whether at least one control was checked and none responded.
func ReferencesOffline(results []Result) bool {
	checked := false
	for _, r := range results {
		if r.Target.Group != ReferenceGroup {
			continue
		}
		if r.Status == OK || r.Status == Slow {
			return false
		}
		checked = true
	}
	return checked
}

// DefaultTargets — базовый набор проверок по сервисам.
// Страницы выбраны так, чтобы ответ был больше 64 КБ: иначе обрыв на 16–20 КБ не увидеть.
func DefaultTargets() []Target {
	return append([]Target{
		{Name: "YouTube: сайт", Group: "youtube", Kind: KindPage, Host: "www.youtube.com", Weight: 2},
		{Name: "YouTube: превью", Group: "youtube", Kind: KindPage, Host: "i.ytimg.com", Path: "/vi/dQw4w9WgXcQ/maxresdefault.jpg", Weight: 2},
		// Видеосервер принимает 64 КБ и отвечает 404 — этого хватает, чтобы поймать обрыв на 16–20 КБ.
		// Когда узел сети известен, проверка идёт на нём (WithYouTubeNode).
		{Name: "YouTube: видеосервер", Group: "youtube", Kind: KindUpload, Host: videoRedirector, Weight: 3},
		{Name: "YouTube: QUIC", Group: "youtube", Kind: KindQUIC, Host: "www.youtube.com", Weight: 2},

		{Name: "Discord: сайт", Group: "discord", Kind: KindPage, Host: "discord.com", Weight: 2},
		{Name: "Discord: gateway", Group: "discord", Kind: KindTLS, Host: "gateway.discord.gg", Weight: 3},
		{Name: "Discord: CDN", Group: "discord", Kind: KindImage, Host: "cdn.discordapp.com", Path: discordImagePath, Weight: 2},
		{Name: "Discord: картинки", Group: "discord", Kind: KindImage, Host: "media.discordapp.net", Path: discordImagePath, Weight: 2},
		// External previews are a secondary signal in strategy selection.
		{Name: "Discord: внешние картинки 1", Group: "discord", Kind: KindImage, Host: "images-ext-1.discordapp.net", Path: discordPreviewPath, Weight: 1},
		{Name: "Discord: внешние картинки 2", Group: "discord", Kind: KindImage, Host: "images-ext-2.discordapp.net", Path: discordPreviewPath, Weight: 1},
		{Name: "Discord: обновления", Group: "discord", Kind: KindTLS, Host: "updates.discord.com", Weight: 1},
		// Отсюда приложение Discord скачивает обновления; если сервер недоступен,
		// оно висит на «Checking for updates…».
		{Name: "Discord: загрузка обновлений", Group: "discord", Kind: KindTLS, Host: "stable.dl2.discordapp.net", Weight: 2},
		// Активности (встроенные игры) открываются с <id приложения>.discordsays.com; это Watch Together.
		{Name: "Discord: активности", Group: "discord", Kind: KindTLS, Host: "880218394199220334.discordsays.com", Weight: 1},

		{Name: "Cloudflare: сайт", Group: "cloudflare", Kind: KindPage, Host: "www.cloudflare.com", Weight: 2},
		{Name: "Cloudflare: cdnjs", Group: "cloudflare", Kind: KindPage, Host: "cdnjs.cloudflare.com", Path: "/ajax/libs/jquery/3.7.1/jquery.min.js", Weight: 2},

		// Google STUN попадает в UDP-фильтр стратегий Flowseal (19294–19344), Cloudflare — нет:
		// вторая цель показывает, проходит ли STUN вообще, без участия обхода.
		{Name: "Звонки: STUN Google", Group: "calls", Kind: KindSTUN, Host: "stun.l.google.com", Port: 19302, Weight: 2},
		{Name: "Звонки: STUN Cloudflare", Group: "calls", Kind: KindSTUN, Host: "stun.cloudflare.com", Port: 3478, Weight: 1},

		{Name: "Telegram: сайт", Group: "telegram", Kind: KindPage, Host: "telegram.org", Weight: 1},
		// Через этот WebSocket работает прокси FI для Telegram Desktop.
		{Name: "Telegram: канал прокси", Group: "telegram", Kind: KindWS, Host: "kws2.web.telegram.org", Path: "/apiws", Weight: 2},

		{Name: "Instagram", Group: "blocked", Kind: KindPage, Host: "www.instagram.com", Weight: 1},
		{Name: "X (Twitter)", Group: "blocked", Kind: KindPage, Host: "x.com", Weight: 1},
		{Name: "RuTracker", Group: "blocked", Kind: KindPage, Host: "rutracker.org", Path: "/forum/index.php", Weight: 1},
	}, ReferenceTargets()...)
}

// hostingSuiteURL — набор сайтов на зарубежных хостингах от hyperion-cs/dpi-checkers (Apache-2.0).
const hostingSuiteURL = "https://hyperion-cs.github.io/dpi-checkers/ru/tcp-16-20/suite.v2.json"

// LoadHostingSuite загружает цели для проверки обрыва «16–20 КБ» по хостингам.
func LoadHostingSuite(ctx context.Context) ([]Target, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, hostingSuiteURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("hosting suite: HTTP %d", resp.StatusCode)
	}

	var suite []struct {
		ID       string `json:"id"`
		Provider string `json:"provider"`
		Host     string `json:"host"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&suite); err != nil {
		return nil, fmt.Errorf("hosting suite: %w", err)
	}
	targets := make([]Target, 0, len(suite))
	for _, s := range suite {
		targets = append(targets, Target{
			Name:   s.Provider + " " + s.ID,
			Group:  "hosting",
			Kind:   KindUpload,
			Host:   s.Host,
			Weight: 1,
		})
	}
	return targets, nil
}

// Hosts возвращает уникальные хосты целей — для временного hostlist стенда.
func Hosts(targets []Target) []string {
	seen := make(map[string]bool, len(targets))
	var hosts []string
	for _, t := range targets {
		if !seen[t.Host] {
			seen[t.Host] = true
			hosts = append(hosts, t.Host)
		}
	}
	return hosts
}
