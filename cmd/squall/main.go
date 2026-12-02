package main

import (
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/ben/ikite-go/internal/config"
	"github.com/ben/ikite-go/internal/db"
	"github.com/ben/ikite-go/internal/notify/telegram"
	"github.com/ben/ikite-go/internal/squall"
	"github.com/ben/ikite-go/internal/store"
	"github.com/ben/ikite-go/internal/translate"
)

// squall runs one pass of the Kiryat Haim squall alerts: new radar frames,
// upwind stations, storms measured at the spot, and post-storm tuning. The
// systemd timer runs it every minute.
func main() {
	backfillFrom := flag.String("backfill-lightning-from", "", "store lightning frames from this local time (2006-01-02T15:04) instead of a normal run")
	backfillTo := flag.String("backfill-lightning-to", "", "…until this local time")
	dryTune := flag.Bool("dry-tune", false, "replay the tuning window and re-fit the rules without saving or sending anything; log the cost")
	rainBacktest := flag.Bool("rain-backtest", false, "replay the radar archive with every candidate rain rule against the rain gauge; print the scores")
	rainTimeline := flag.String("rain-timeline", "", "print the rain forecast of every radar frame between two local times (2006-01-02T15:04,2006-01-02T15:04) and the gauge")
	rainSource := flag.String("rain-source", "rv", "with -rain-backtest: rv (RainViewer as live), rv-lag (RainViewer read 10 min earlier), ims (IMS radar), both, or ens (both radars on one timeline: wet-rule fix, fine motion, motion ensemble)")
	rainExtra := flag.String("rain-extra", "", "with -rain-backtest: comma-separated local rain starts (2006-01-02T15:04) not yet in rain_report")
	rainSave := flag.Bool("rain-save", false, "with -rain-timeline: also store each frame's forecast in rain_cast")
	rainStatus := flag.Bool("rain-status", false, "print the rain bot's reply to \"status\" and exit; sends nothing")
	flag.Parse()

	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	cfg, err := config.Load()
	if err != nil {
		log.Error("config", "err", err)
		os.Exit(1)
	}
	sqlDB, err := db.Open(cfg.DSN)
	if err != nil {
		log.Error("db open", "err", err)
		os.Exit(1)
	}
	defer sqlDB.Close()

	tg := telegram.New(cfg.TelegramStormToken, cfg.TelegramStormChatID)
	if !tg.Enabled() {
		log.Warn("squall: TELEGRAM_STORM_TOKEN / TELEGRAM_STORM_CHAT_ID not set; alerts are recorded but not sent")
	}
	rainTG := telegram.New(cfg.TelegramRainToken, cfg.TelegramRainChatID)
	if !rainTG.Enabled() {
		log.Warn("squall: TELEGRAM_RAIN_TOKEN / TELEGRAM_RAIN_CHAT_ID not set; rain alerts go to the storm bot")
	}
	svc := &squall.Service{
		Store:      store.New(sqlDB),
		Log:        log,
		Radar:      squall.NewClient(),
		TG:         tg,
		RainTG:     rainTG,
		ArchiveDir: cfg.SquallArchiveDir,
		IMSData:    squall.NewIMSData(cfg.IMSDataUser, cfg.IMSDataPass),
		TZ:         cfg.Timezone,
		Target:     squall.KiryatHaim,
		Translate:  translate.New(),
	}
	if *backfillFrom != "" {
		from, err1 := time.ParseInLocation("2006-01-02T15:04", *backfillFrom, cfg.Timezone)
		to, err2 := time.ParseInLocation("2006-01-02T15:04", *backfillTo, cfg.Timezone)
		if err1 != nil || err2 != nil || to.Before(from) {
			log.Error("backfill: bad -backfill-lightning-from/-to")
			os.Exit(2)
		}
		n, err := svc.BackfillLightning(from, to, time.Now().In(cfg.Timezone))
		log.Info("lightning backfill", "frames", n, "err", err)
		if err != nil {
			os.Exit(1)
		}
		return
	}
	if *rainTimeline != "" {
		parts := strings.Split(*rainTimeline, ",")
		var from, to time.Time
		var err1, err2 error
		if len(parts) == 2 {
			from, err1 = time.ParseInLocation("2006-01-02T15:04", parts[0], cfg.Timezone)
			to, err2 = time.ParseInLocation("2006-01-02T15:04", parts[1], cfg.Timezone)
		}
		if len(parts) != 2 || err1 != nil || err2 != nil {
			log.Error("rain timeline: want FROM,TO")
			os.Exit(2)
		}
		if err := svc.RainTimeline(from, to, *rainSave); err != nil {
			log.Error("rain timeline", "err", err)
			os.Exit(1)
		}
		return
	}
	if *rainStatus {
		txt, err := svc.RainStatusNow(time.Now())
		if err != nil {
			log.Error("rain status", "err", err)
			os.Exit(1)
		}
		fmt.Println(txt)
		return
	}
	if *rainBacktest {
		if err := svc.RainBacktest(time.Now(), *rainSource, rainExtraTimes(*rainExtra, cfg.Timezone)); err != nil {
			log.Error("rain backtest", "err", err)
			os.Exit(1)
		}
		return
	}
	if *dryTune {
		if err := svc.DryTune(time.Now()); err != nil {
			log.Error("dry tune", "err", err)
			os.Exit(1)
		}
		return
	}
	if err := svc.Run(time.Now()); err != nil {
		log.Error("squall run", "err", err)
		os.Exit(1)
	}
}

func rainExtraTimes(v string, tz *time.Location) []time.Time {
	var out []time.Time
	for _, p := range strings.Split(v, ",") {
		if t, err := time.ParseInLocation("2006-01-02T15:04", strings.TrimSpace(p), tz); err == nil {
			out = append(out, t)
		}
	}
	return out
}
