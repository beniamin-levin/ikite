package main

import (
	"flag"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/ben/ikite-go/internal/collector"
	"github.com/ben/ikite-go/internal/config"
	"github.com/ben/ikite-go/internal/db"
	"github.com/ben/ikite-go/internal/store"
)

func main() {
	backfill := flag.Int("backfill", 0, "also replay this many previous days, each calibrated only on the days before it")
	backtest := flag.Int("backtest", 0, "score the calibration methods over this many past days (nothing is written)")
	nowcast := flag.Bool("nowcast", false, "re-issue the rest of today from the meters (hourly)")
	nowcastBacktest := flag.Int("nowcast-backtest", 0, "score the hourly nowcast settings over this many past days (nothing is written)")
	explain := flag.String("explain", "", "print how the estimate for SPOT on DATE was built, model by model (e.g. kh:2026-11-08); nothing is written")
	upsideBacktest := flag.Int("upside-backtest", 0, "score candidate 'could reach' figures over this many past days (nothing is written)")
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

	svc := &collector.EstimateService{Cfg: cfg, Store: store.New(sqlDB), Log: log}
	if *nowcastBacktest > 0 {
		if err := svc.NowcastBacktest(os.Stdout, time.Now(), *nowcastBacktest); err != nil {
			log.Error("nowcast backtest failed", "err", err)
			os.Exit(1)
		}
		return
	}
	if *upsideBacktest > 0 {
		if err := svc.UpsideBacktest(os.Stdout, time.Now(), *upsideBacktest); err != nil {
			log.Error("upside backtest failed", "err", err)
			os.Exit(1)
		}
		return
	}
	if *explain != "" {
		spot, date, _ := strings.Cut(*explain, ":")
		day, err := time.ParseInLocation("2006-01-02", date, cfg.Timezone)
		if err != nil {
			log.Error("explain: want SPOT:YYYY-MM-DD", "err", err)
			os.Exit(1)
		}
		if err := svc.Explain(os.Stdout, spot, day); err != nil {
			log.Error("explain failed", "err", err)
			os.Exit(1)
		}
		return
	}
	if *nowcast {
		if err := svc.Nowcast(time.Now()); err != nil {
			log.Error("nowcast failed", "err", err)
			os.Exit(1)
		}
		return
	}
	if *backtest > 0 {
		if err := svc.Backtest(os.Stdout, time.Now(), *backtest); err != nil {
			log.Error("backtest failed", "err", err)
			os.Exit(1)
		}
		return
	}
	if err := svc.Run(time.Now(), *backfill); err != nil {
		log.Error("estimate failed", "err", err)
		os.Exit(1)
	}
}
