// Copyright (C) 2026 Carl-Philip Hänsch
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/pprof"
	"sync"
	"syscall"
)

// Publish owner-only snapshots without exposing partially written profiles.
func writeProfileSnapshot(filename string, write func(io.Writer) error) error {
	file, err := os.CreateTemp(filepath.Dir(filename), ".memcp-profile-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if err := write(file); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), filename)
}

func startHeapProfiler(filename string) func() {
	if filename == "" {
		return func() {}
	}
	write := func() {
		// Preserve the running load: neither snapshot forces a collection.
		if err := writeProfileSnapshot(filename, pprof.WriteHeapProfile); err != nil {
			fmt.Fprintf(os.Stderr, "heap profile: %v\n", err)
		}
		goroutines := pprof.Lookup("goroutine")
		if goroutines == nil {
			fmt.Fprintln(os.Stderr, "goroutine profile: unavailable")
			return
		}
		if err := writeProfileSnapshot(filename+".goroutines.txt", func(writer io.Writer) error {
			return goroutines.WriteTo(writer, 2)
		}); err != nil {
			fmt.Fprintf(os.Stderr, "goroutine profile: %v\n", err)
		}
	}
	requests := make(chan os.Signal, 1)
	signal.Notify(requests, syscall.SIGUSR1)
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-requests:
				write()
			case <-stop:
				return
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			signal.Stop(requests)
			close(stop)
			<-done
			write()
		})
	}
}
