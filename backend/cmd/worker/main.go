package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"agentowl/backend/internal/app"
	"agentowl/backend/internal/integration"
	"agentowl/backend/internal/platform"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	cfg, e := platform.LoadConfig()
	if e != nil {
		slog.Error("configuration invalid", "reason", e.Error())
		os.Exit(1)
	}
	worker, e := app.NewWorker(ctx, cfg)
	if e != nil {
		slog.Error("service configuration invalid")
		os.Exit(1)
	}
	defer worker.Services.Close()
	if len(os.Args) == 2 && os.Args[1] == "lark-import" {
		if err := worker.Services.Core.ImportLark(ctx, os.Stdin, os.Stdout); err != nil {
			slog.Error("lark-import", "reason", err.Error())
			os.Exit(1)
		}
		return
	}
	worker.Services.Core.Skills, e = integration.PackagedSkills(ctx)
	if e != nil {
		slog.Error("cannot load packaged skills", "reason", e)
		os.Exit(1)
	}
	slog.Info("worker started")
	if e = worker.Run(ctx); e != nil {
		slog.Error("worker stopped")
		os.Exit(1)
	}
}
