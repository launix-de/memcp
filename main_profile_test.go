// Copyright (C) 2026 Carl-Philip Hänsch
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestProfileSnapshotAtomicOwnerOnlyPublication(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "snapshot")
	if err := os.WriteFile(path, []byte("previous"), 0644); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	done := make(chan error, 1)
	joined := false
	t.Cleanup(func() {
		once.Do(func() { close(release) })
		if !joined {
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Error("snapshot writer did not retire")
			}
		}
	})
	go func() {
		done <- writeProfileSnapshot(path, func(writer io.Writer) error {
			if _, err := io.WriteString(writer, "complete-"); err != nil {
				return err
			}
			close(entered)
			<-release
			_, err := io.WriteString(writer, "snapshot")
			return err
		})
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("snapshot writer did not enter")
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "previous" {
		t.Fatalf("partial snapshot replaced its previous value: %q, %v", got, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".memcp-profile-") {
			info, err := entry.Info()
			if err != nil || info.Mode().Perm() != 0600 {
				t.Fatalf("private pending snapshot mode is not0600: %v, %v", info, err)
			}
		}
	}
	once.Do(func() { close(release) })
	select {
	case err := <-done:
		joined = true
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("snapshot publication did not complete")
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "complete-snapshot" {
		t.Fatalf("published snapshot = %q, %v", got, err)
	}
	requireSnapshotOwnerMode(t, path)
	requireNoProfileTemporaryFiles(t, dir)
}

func TestProfileSnapshotFailurePreservesPreviousFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "snapshot")
	if err := os.WriteFile(path, []byte("previous"), 0600); err != nil {
		t.Fatal(err)
	}
	sentinel := errors.New("owned snapshot writer failed")
	err := writeProfileSnapshot(path, func(writer io.Writer) error {
		if _, err := io.WriteString(writer, "partial"); err != nil {
			return err
		}
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("snapshot lost the writer error: %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "previous" {
		t.Fatalf("failed snapshot replaced the previous file: %q, %v", got, err)
	}
	requireNoProfileTemporaryFiles(t, dir)
	missing := filepath.Join(dir, "missing-parent", "snapshot")
	if err := writeProfileSnapshot(missing, func(writer io.Writer) error {
		_, err := io.WriteString(writer, "unexpected")
		return err
	}); err == nil {
		t.Fatal("snapshot silently created an absent parent directory")
	}
	if _, err := os.Stat(filepath.Dir(missing)); !os.IsNotExist(err) {
		t.Fatalf("snapshot created or changed the missing parent: %v", err)
	}
}

func requireSnapshotOwnerMode(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("snapshot permissions at %s: %v, %v", path, info, err)
	}
}

func requireNoProfileTemporaryFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".memcp-profile-") {
			t.Fatalf("snapshot leaked temporary file %s", entry.Name())
		}
	}
}

type profileChildOutput struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (output *profileChildOutput) Write(value []byte) (int, error) {
	output.mu.Lock()
	defer output.mu.Unlock()
	return output.buffer.Write(value)
}

func (output *profileChildOutput) text() string {
	output.mu.Lock()
	defer output.mu.Unlock()
	return output.buffer.String()
}

type heapProfileTestChild struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	output *profileChildOutput
	done   <-chan error
	joined bool
}

func startHeapProfileTestChild(t *testing.T, mode, dir string) *heapProfileTestChild {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	command := exec.CommandContext(ctx, os.Args[0],
		"-test.run=^TestHeapProfilerOwnedChild$", "-test.timeout=15s")
	command.Env = append(os.Environ(),
		"MEMCP_HEAP_PROFILE_TEST_CHILD="+mode,
		"MEMCP_HEAP_PROFILE_TEST_DIR="+dir)
	input, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output := &profileChildOutput{}
	command.Stdout = output
	var stderr bytes.Buffer
	command.Stderr = &stderr
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	child := &heapProfileTestChild{cmd: command, stdin: input, output: output, done: done}
	t.Cleanup(func() {
		_ = input.Close()
		if !child.joined {
			_ = command.Process.Kill()
			select {
			case <-done:
				child.joined = true
			case <-time.After(5 * time.Second):
				t.Error("owned profile child did not retire")
			}
		}
		if child.joined && stderr.Len() != 0 {
			t.Logf("owned profile child stderr:\n%s", stderr.String())
		}
	})
	return child
}

func (child *heapProfileTestChild) expect(t *testing.T, wanted string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(child.output.text(), "MEMCP_PROFILE_TEST:"+wanted+"\n") {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("owned profile child did not report %q", wanted)
}

func (child *heapProfileTestChild) wait(t *testing.T) {
	t.Helper()
	select {
	case err := <-child.done:
		child.joined = true
		if err != nil {
			t.Fatalf("owned profile child failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("owned profile child did not exit")
	}
}

func TestHeapProfilerDisabledCreatesNoArtifacts(t *testing.T) {
	dir := t.TempDir()
	child := startHeapProfileTestChild(t, "disabled", dir)
	child.expect(t, "disabled")
	child.wait(t)
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("disabled profiling created artifacts: %v, %v", entries, err)
	}
}

func TestHeapProfilerSignalAndShutdownSnapshots(t *testing.T) {
	dir := t.TempDir()
	child := startHeapProfileTestChild(t, "active", dir)
	child.expect(t, "ready")
	// Signal only the exact disposable child created and retained above.
	if err := child.cmd.Process.Signal(syscall.SIGUSR1); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "heap.pprof")
	stackPath := path + ".goroutines.txt"
	var first []byte
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		first, _ = os.ReadFile(stackPath)
		if bytes.Contains(first, []byte("heapSnapshotActiveFrame")) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !bytes.Contains(first, []byte("heapSnapshotActiveFrame")) {
		t.Fatal("signal did not publish the active owned frame")
	}
	if bytes.Contains(first, []byte("heapSnapshotShutdownFrame")) {
		t.Fatal("signal artifact already contains the later shutdown frame")
	}
	requireHeapProfileGZIP(t, path)
	requireSnapshotOwnerMode(t, path)
	requireSnapshotOwnerMode(t, stackPath)
	if _, err := io.WriteString(child.stdin, "stop\n"); err != nil {
		t.Fatal(err)
	}
	child.expect(t, "stopped")
	child.wait(t)
	final, err := os.ReadFile(stackPath)
	if err != nil || !bytes.Contains(final, []byte("heapSnapshotShutdownFrame")) {
		t.Fatalf("shutdown did not publish its final owned frame: %v", err)
	}
	// The extracted helper deliberately rewrites its destination at stop.
	// First-timeout retention belongs to a separate runner-owned immutable copy.
	if bytes.Equal(first, final) {
		t.Fatal("shutdown snapshot did not replace the earlier signal snapshot")
	}
	requireHeapProfileGZIP(t, path)
	requireSnapshotOwnerMode(t, path)
	requireSnapshotOwnerMode(t, stackPath)
	requireNoProfileTemporaryFiles(t, dir)
}

func requireHeapProfileGZIP(t *testing.T, path string) {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	reader, err := gzip.NewReader(file)
	if err != nil {
		t.Fatalf("heap profile is not a gzip stream: %v", err)
	}
	defer reader.Close()
	content, err := io.ReadAll(io.LimitReader(reader, 16*1024*1024+1))
	if err != nil || len(content) == 0 || len(content) > 16*1024*1024 {
		t.Fatalf("invalid or unexpectedly large test heap profile: bytes=%d error=%v", len(content), err)
	}
}

// These helpers keep a named active frame in this existing Go test binary.
// No SQL engine, compiler, DB fixture or external process is started in the child.
//
//go:noinline
func heapSnapshotActiveFrame(ready chan<- struct{}, release <-chan struct{}) {
	close(ready)
	<-release
}

//go:noinline
func heapSnapshotShutdownFrame(ready chan<- struct{}, release <-chan struct{}) {
	close(ready)
	<-release
}

func TestHeapProfilerOwnedChild(t *testing.T) {
	mode := os.Getenv("MEMCP_HEAP_PROFILE_TEST_CHILD")
	if mode == "" {
		return
	}
	dir := os.Getenv("MEMCP_HEAP_PROFILE_TEST_DIR")
	if dir == "" {
		t.Fatal("owned profile child requires a parent-owned directory")
	}
	if mode == "disabled" {
		stop := startHeapProfiler("")
		stop()
		stop()
		fmt.Println("MEMCP_PROFILE_TEST:disabled")
		return
	}
	if mode != "active" {
		t.Fatalf("unknown child mode %q", mode)
	}
	previousGC := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(previousGC)
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	path := filepath.Join(dir, "heap.pprof")
	stop := startHeapProfiler(path)
	defer stop()
	activeReady, activeRelease := make(chan struct{}), make(chan struct{})
	defer close(activeRelease)
	go heapSnapshotActiveFrame(activeReady, activeRelease)
	<-activeReady
	fmt.Println("MEMCP_PROFILE_TEST:ready")
	command, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil || command != "stop\n" {
		t.Fatalf("owned profile child stop request = %q, %v", command, err)
	}
	shutdownReady, shutdownRelease := make(chan struct{}), make(chan struct{})
	defer close(shutdownRelease)
	go heapSnapshotShutdownFrame(shutdownReady, shutdownRelease)
	<-shutdownReady
	stop()
	stop()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	if after.NumGC != before.NumGC {
		t.Fatalf("snapshot forced a collection: before=%d after=%d", before.NumGC, after.NumGC)
	}
	fmt.Println("MEMCP_PROFILE_TEST:stopped")
}
