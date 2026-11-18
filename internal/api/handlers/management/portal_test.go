package management

import (
	"fmt"
	"testing"
	"time"
)

func TestPortalThrottleBoundedAndExpiry(t *testing.T) {
	var throttle portalThrottle
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 5; i++ {
		if wait := throttle.reserve("127.0.0.1", "alice", now); wait != 0 {
			t.Fatal("premature throttle")
		}
	}
	if wait := throttle.reserve("127.0.0.1", "alice", now); wait != 5*time.Minute {
		t.Fatal("wrong retry interval")
	}
	if wait := throttle.reserve("127.0.0.1", "alice", now.Add(5*time.Minute)); wait != 0 {
		t.Fatal("bucket did not expire")
	}
	var full portalThrottle
	for i := 0; i < 512; i++ {
		if wait := full.reserve(fmt.Sprint(i), "alice", now); wait != 0 {
			t.Fatal("premature capacity limit")
		}
	}
	if wait := full.reserve("new", "alice", now.Add(time.Minute)); wait != 4*time.Minute {
		t.Fatal("capacity limit retry incorrect")
	}
	if len(full.buckets) > 1024 {
		t.Fatal("bucket bound exceeded")
	}
}

func TestPortalThrottleSuccessReleasesOnlyItsOwnReservation(t *testing.T) {
	var throttle portalThrottle
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 4; i++ {
		throttle.reserve("ip", "alice", now)
	}
	throttle.reserve("ip", "alice", now)
	throttle.success("ip", "alice")
	if throttle.reserve("ip", "alice", now) != 0 {
		t.Fatal("successful reservation was not released")
	}
	if throttle.reserve("ip", "alice", now) == 0 {
		t.Fatal("success erased other failures")
	}
}
