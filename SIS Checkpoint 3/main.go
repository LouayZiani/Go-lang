package main

import (
	"context"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"contrastchecker/internal/httpapi"
	"contrastchecker/internal/task"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run() error {
	addr := flag.String("addr", ":8080", "address to listen on")
	workers := flag.Int("workers", task.DefaultWorkers, "number of workers")
	queue := flag.Int("queue", task.DefaultQueueCapacity, "task queue capacity")
	taskTimeout := flag.Duration("task-timeout", 5*time.Second, "max processing time per task (0 disables)")
	delay := flag.Duration("delay", 300*time.Millisecond, "simulated extra processing time per task")
	shutdownTimeout := flag.Duration("shutdown-timeout", 10*time.Second, "max time to wait for shutdown")
	flag.Parse()

	svc := task.NewService(task.WCAGProcessor{Delay: *delay})
	pool, err := task.NewPool(svc, *workers, *queue, task.WithTaskTimeout(*taskTimeout))
	if err != nil {
		return err
	}

	listener, err := net.Listen("tcp", *addr)
	if err != nil {
		pool.Stop()
		return err
	}

	srv := httpapi.NewServer(svc, pool)
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(listener) }()

	fmt.Printf("listening on %s (%d workers, queue %d, task timeout %v)\n",
		listener.Addr(), pool.Workers(), pool.QueueCapacity(), *taskTimeout)

	signals, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	select {
	case err := <-serveErr:
		pool.Stop()
		return err
	case <-signals.Done():
	}
	stop()

	fmt.Println("shutting down...")
	ctx, cancel := context.WithTimeout(context.Background(), *shutdownTimeout)
	defer cancel()

	if err := srv.Shutdown(ctx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	if err := <-serveErr; err != nil {
		return err
	}
	fmt.Println("shutdown complete")
	return nil
}
