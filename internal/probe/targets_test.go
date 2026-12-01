package probe

import "testing"

// Картинки Discord замирают на 16–20 КБ, хотя рукопожатие проходит: одна проверка TLS
// этого не видит. Хосты картинок должны проверяться передачей данных.
func TestDiscordMediaTargets(t *testing.T) {
	want := map[string]struct {
		path   string
		weight int
	}{
		"cdn.discordapp.com":          {discordImagePath, 2},
		"media.discordapp.net":        {discordImagePath, 2},
		"images-ext-1.discordapp.net": {discordPreviewPath, 1},
		"images-ext-2.discordapp.net": {discordPreviewPath, 1},
	}
	seen := make(map[string]bool, len(want))
	for _, target := range DefaultTargets() {
		expected, ok := want[target.Host]
		if !ok {
			continue
		}
		seen[target.Host] = true
		if target.Group != "discord" {
			t.Errorf("%s: группа %q, нужна discord", target.Host, target.Group)
		}
		if target.Kind != KindImage || target.Path != expected.path || target.Weight != expected.weight {
			t.Errorf("%s: unexpected probe configuration: %+v", target.Host, target)
		}
	}
	for host := range want {
		if !seen[host] {
			t.Errorf("нет проверки %s", host)
		}
	}
}
