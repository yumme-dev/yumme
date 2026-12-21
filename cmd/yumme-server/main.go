package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/yumme-dev/yumme/internal/controlplane/cli"
	"github.com/yumme-dev/yumme/internal/controlplane/webui"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := cli.Execute(ctx, os.Args[1:], webui.FS()); err != nil {
		log.Fatal(err)
	}
}
