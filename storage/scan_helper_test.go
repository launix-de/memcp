// Copyright (C) 2026 Carl-Philip Hänsch
// SPDX-License-Identifier: GPL-3.0-or-later

package storage

import (
	"testing"
	"time"
)

func TestScanLogFlushRequiresAcknowledgement(t *testing.T) {
	queue := make(chan scanLogEvent, 1)
	queue <- scanLogEvent{table: "earlier"}
	timeout := time.NewTimer(5 * time.Second)
	defer timeout.Stop()
	result := make(chan bool, 1)
	go func() { result <- flushScanLog(queue, timeout.C) }()
	if event := <-queue; event.table != "earlier" {
		t.Fatal("marker overtook an earlier scan")
	}
	select {
	case event := <-queue:
		if event.completed == nil {
			t.Fatal("missing completion marker")
		}
		select {
		case <-result:
			t.Fatal("flush returned before acknowledgement")
		default:
		}
		close(event.completed)
	case <-time.After(5 * time.Second):
		t.Fatal("missing marker")
	}
	if !<-result {
		t.Fatal("worker acknowledgement was lost")
	}
}

func TestScanLogFlushCanAbandonWait(t *testing.T) {
	timeout := make(chan time.Time)
	close(timeout)
	if flushScanLog(make(chan scanLogEvent), timeout) {
		t.Fatal("blocked submission reported success")
	}
	queue := make(chan scanLogEvent)
	limit := make(chan time.Time)
	result := make(chan bool, 1)
	go func() { result <- flushScanLog(queue, limit) }()
	marker := <-queue
	close(limit)
	if <-result {
		t.Fatal("missing acknowledgement reported success")
	}
	close(marker.completed)
}
