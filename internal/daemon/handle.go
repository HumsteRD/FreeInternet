package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Handle выполняет запрос окна. Методы, меняющие состояние, возвращают свежий статус,
// чтобы окно перерисовалось без лишнего запроса. Изменение выполняется до снимка статуса:
// в return оба выражения вычисляются слева направо.
func (d *Daemon) Handle(ctx context.Context, method string, params json.RawMessage) (any, error) {
	var on struct {
		On bool `json:"on"`
	}
	var host struct {
		Host  string `json:"host"`
		Force bool   `json:"force"` // добавить, даже если сайт открывается
	}

	var err error
	switch method {
	case "status":
	case "set_enabled":
		if err = decode(params, &on); err == nil {
			err = d.SetEnabled(on.On)
		}
	case "pause":
		var p struct {
			Minutes int `json:"minutes"`
		}
		if err = decode(params, &p); err == nil {
			err = d.Pause(p.Minutes)
		}
	case "set_ipset":
		var p struct {
			Mode string `json:"mode"`
		}
		if err = decode(params, &p); err == nil {
			err = d.SetIpset(p.Mode)
		}
	case "set_preset":
		var p struct {
			ID string `json:"id"`
			On bool   `json:"on"`
		}
		if err = decode(params, &p); err == nil {
			err = d.SetPreset(p.ID, p.On)
		}
	case "check":
		checkCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		_, err = d.Check(checkCtx)
		cancel()
		if err != nil {
			return nil, err
		}
	case "select":
		err = d.StartAutoSelect()
	case "set_strategy":
		var p struct {
			Name string `json:"name"`
		}
		if err = decode(params, &p); err == nil {
			err = d.SetStrategy(p.Name)
		}
	case "cancel":
		d.CancelTask()
	case "add_site":
		if err := decode(params, &host); err != nil {
			return nil, err
		}
		siteCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
		defer cancel()
		res, err := d.AddSite(siteCtx, host.Host, host.Force)
		if err == nil && res.Added {
			d.recheckSoon() // иначе плитка «Сайты» до следующей проверки показывает «Пусто»
		}
		return res, err
	case "import_sites":
		var p struct {
			Sites []ImportEntry `json:"sites"`
		}
		if err := decode(params, &p); err != nil {
			return nil, err
		}
		added, err := d.ImportSites(p.Sites)
		if err != nil {
			return nil, err
		}
		return map[string]any{"added": added, "status": d.Status()}, nil
	case "remove_site":
		if err = decode(params, &host); err == nil {
			if err = d.RemoveSite(host.Host); err == nil {
				d.recheckSoon()
			}
		}
	case "set_game_mode":
		var p struct {
			Mode string `json:"mode"`
		}
		if err = decode(params, &p); err == nil {
			err = d.SetGameMode(p.Mode)
		}
	case "set_auto_fix":
		if err = decode(params, &on); err == nil {
			err = d.SetAutoFix(on.On)
		}
	case "set_telegram":
		if err = decode(params, &on); err == nil {
			err = d.SetTelegram(on.On)
		}
	case "set_telegram_shared_cf":
		if err = decode(params, &on); err == nil {
			err = d.SetTelegramSharedCF(on.On)
		}
	case "add_custom_strategy":
		var p struct {
			Name string `json:"name"`
			Text string `json:"text"`
		}
		if err = decode(params, &p); err == nil {
			err = d.AddCustomStrategy(p.Name, p.Text)
		}
	case "remove_custom_strategy":
		var p struct {
			Name string `json:"name"`
		}
		if err = decode(params, &p); err == nil {
			err = d.RemoveCustomStrategy(p.Name)
		}
	case "set_browser_quic_off":
		if err = decode(params, &on); err == nil {
			err = d.SetBrowserQUICOff(on.On)
		}
	case "set_public_dns":
		if err = decode(params, &on); err == nil {
			err = d.SetPublicDNS(on.On)
		}
	case "set_quic_auto":
		if err = decode(params, &on); err == nil {
			err = d.SetQUICAuto(on.On)
		}
	case "add_via_worker":
		if err = decode(params, &host); err == nil {
			err = d.AddViaWorker(host.Host)
		}
	case "remove_via_worker":
		if err = decode(params, &host); err == nil {
			err = d.RemoveViaWorker(host.Host)
		}
	case "set_via_worker_browsers":
		if err = decode(params, &on); err == nil {
			err = d.SetViaWorkerBrowsers(on.On)
		}
	case "set_youtube_via_worker":
		if err = decode(params, &on); err == nil {
			err = d.SetYouTubeViaWorker(on.On)
		}
	case "worker_code":
		return map[string]string{"code": d.WorkerCode()}, nil
	case "setup_worker":
		var p struct {
			Token    string `json:"token"`
			Region   string `json:"region"`
			Remember bool   `json:"remember"`
		}
		if err = decode(params, &p); err == nil {
			err = d.StartWorkerSetup(p.Token, p.Region, p.Remember)
		}
	case "update_worker":
		err = d.UpdateWorker()
	case "clear_worker_setup":
		d.ClearWorkerSetup()
	case "forget_cf_token":
		err = d.ForgetCloudflareToken()
	case "add_app":
		var p struct {
			Path string `json:"path"`
		}
		if err = decode(params, &p); err == nil {
			err = d.AddApp(p.Path)
		}
	case "remove_app":
		var p struct {
			Path string `json:"path"`
		}
		if err = decode(params, &p); err == nil {
			err = d.RemoveApp(p.Path)
		}
	case "recheck_worker":
		d.recheckWorker()
	case "set_telegram_mini_apps":
		if err = decode(params, &on); err == nil {
			err = d.SetTelegramMiniApps(on.On)
		}
	case "set_telegram_worker":
		var p struct {
			Host string `json:"host"`
		}
		if err = decode(params, &p); err == nil {
			err = d.SetTelegramWorker(p.Host)
		}
	case "set_worker_backups":
		var p struct {
			Hosts []string `json:"hosts"`
		}
		if err = decode(params, &p); err == nil {
			err = d.SetWorkerBackups(p.Hosts)
		}
	case "check_base":
		err = d.CheckBaseUpdate(ctx)
	case "update_base":
		err = d.StartBaseUpdate()
	case "set_auto_update":
		if err = decode(params, &on); err == nil {
			err = d.SetAutoUpdate(on.On)
		}
	case "set_games":
		var p struct {
			Games []string `json:"games"`
		}
		if err = decode(params, &p); err == nil {
			err = d.SetGames(p.Games)
		}
	case "check_app":
		err = d.CheckAppUpdate(ctx)
	case "update_app":
		err = d.StartAppUpdate()
	case "set_app_auto_update":
		if err = decode(params, &on); err == nil {
			err = d.SetAppAutoUpdate(on.On)
		}
	case "diagnose":
		return d.Diagnose(ctx)
	case "fix":
		var p struct {
			ID string `json:"id"`
		}
		if err := decode(params, &p); err != nil {
			return nil, err
		}
		return d.Fix(ctx, p.ID)
	default:
		return nil, fmt.Errorf("неизвестный метод %q", method)
	}
	return d.Status(), err
}

func decode(params json.RawMessage, v any) error {
	if len(params) == 0 {
		return errors.New("нет параметров")
	}
	return json.Unmarshal(params, v)
}
