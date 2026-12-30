package main

import (
	"context"
	"github.com/Mag1cFall/Gemini-Web2API/internal/browserchat"
	"log"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := browserchat.ServeWorker(ctx, "/run/browser/worker.sock", "/profiles"); err != nil {
		log.Fatal(err)
	}
}
