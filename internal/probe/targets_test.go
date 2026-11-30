package probe

import "testing"

// Картинки Discord замирают на 16–20 КБ, хотя рукопожатие проходит: одна проверка TLS
// этого не видит. Хосты картинок должны проверяться передачей данных.
func TestDiscordMediaTargetsUseUpload(t *testing.T) {
	want := map[string]int{ // хост → наименьший допустимый вес
		"cdn.discordapp.com":          2,
		"media.discordapp.net":        2,
		"images-ext-1.discordapp.net": 1,
	}
	seen := make(map[string]bool, len(want))
	for _, target := range DefaultTargets() {
		minWeight, ok := want[target.Host]
		if !ok {
			continue
		}
		seen[target.Host] = true
		if target.Group != "discord" {
			t.Errorf("%s: группа %q, нужна discord", target.Host, target.Group)
		}
		if target.Kind != KindUpload {
			t.Errorf("%s: проверка %q, нужна %q — иначе обрыв на 16–20 КБ не виден", target.Host, target.Kind, KindUpload)
		}
		if target.Weight < minWeight {
			t.Errorf("%s: вес %d, нужно не меньше %d", target.Host, target.Weight, minWeight)
		}
	}
	for host := range want {
		if !seen[host] {
			t.Errorf("нет проверки %s", host)
		}
	}
}
