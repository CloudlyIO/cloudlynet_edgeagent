package collector

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"cloudlynet_edgeagent/goagent/internal/buffer"
	"cloudlynet_edgeagent/goagent/internal/cwmp"
	"cloudlynet_edgeagent/goagent/internal/rules"
)

const alarmRow = "Device.FaultMgmt.CurrentAlarm.1."

// fakeDevice stands in for ReadFresh: answer (when set) writes the device's current values into
// the parameter cache, as onGPV does, after delay.
type fakeDevice struct {
	store  cwmp.Store
	delay  time.Duration
	answer map[string]string // nil: the device does not answer in time

	mu    sync.Mutex
	reads []string
}

func (f *fakeDevice) ReadFresh(deviceID string, paths []string, timeout time.Duration) bool {
	f.mu.Lock()
	f.reads = append(f.reads, deviceID)
	f.mu.Unlock()
	time.Sleep(f.delay)
	if f.answer == nil {
		return false
	}
	for p, v := range f.answer {
		f.store.CacheParam(deviceID, p, v)
	}
	return true
}

func newT3Collector(t *testing.T, devices int) (*Collector, cwmp.Store, []string) {
	t.Helper()
	buf, err := buffer.Open(":memory:", 0)
	if err != nil {
		t.Fatalf("buffer open: %v", err)
	}
	t.Cleanup(func() { buf.Close() })
	ids := make([]string, devices)
	for i := range ids {
		serial := fmt.Sprintf("22056100%02d", i)
		ids[i] = cwmp.CanonicalID(testOUI, testProductClass, serial)
		buf.UpsertDevice(cwmp.DeviceRecord{DeviceID: ids[i], SerialNumber: serial, ProductClass: testProductClass,
			IP: fmt.Sprintf("192.168.8.%d", 10+i)})
		buf.CacheParam(ids[i], "Device.FaultMgmt.CurrentAlarmNumberOfEntries", "0")
	}
	return New(cwmp.NewServer("0.0.0.0:7547", buf), rules.DefaultEngine(), ""), buf, ids
}

var raisedAlarm = map[string]string{
	"Device.FaultMgmt.CurrentAlarmNumberOfEntries": "1",
	alarmRow + "EventType":                         "Communications Alarm",
	alarmRow + "PerceivedSeverity":                 "Critical",
	alarmRow + "SpecificProblem":                   "S1 link down",
	alarmRow + "ProbableCause":                     "Loss of Signal",
	alarmRow + "EventTime":                         "2026-12-14T08:00:00Z",
}

// TestT3ReportsAnAlarmRaisedSinceTheLastCycle is the #443-Z5 crux: the T3 batch must carry the
// device's alarm table as read in THIS cycle. It used to carry the cached table and only queue a
// read for the next cycle, so a raise took up to two T3 cycles (10 min) to reach the cloud.
func TestT3ReportsAnAlarmRaisedSinceTheLastCycle(t *testing.T) {
	c, store, ids := newT3Collector(t, 1)
	c.reader = &fakeDevice{store: store, answer: raisedAlarm}

	_, alarms, err := c.CollectTier(context.Background(), 3)
	if err != nil {
		t.Fatalf("CollectTier: %v", err)
	}
	if len(alarms) != 1 {
		t.Fatalf("alarms = %+v, want the alarm raised since the last cycle", alarms)
	}
	a := alarms[0]
	if a.CWMPID != ids[0] || a.Severity != "critical" || a.ProbableCause != "Loss of Signal" {
		t.Fatalf("unexpected alarm: %+v", a)
	}
}

func TestT3ReportsAClearInTheSameCycle(t *testing.T) {
	c, store, _ := newT3Collector(t, 1)
	for p, v := range raisedAlarm {
		store.CacheParam(c.acs.Store().ListDevices()[0].DeviceID, p, v)
	}
	c.reader = &fakeDevice{store: store, answer: map[string]string{"Device.FaultMgmt.CurrentAlarmNumberOfEntries": "0"}}

	_, alarms, _ := c.CollectTier(context.Background(), 3)
	if len(alarms) != 0 {
		t.Fatalf("alarms = %+v, want none once the device cleared it", alarms)
	}
}

func TestT3FallsBackToTheCacheWhenTheDeviceDoesNotAnswer(t *testing.T) {
	c, store, ids := newT3Collector(t, 1)
	for p, v := range raisedAlarm {
		store.CacheParam(ids[0], p, v)
	}
	c.reader = &fakeDevice{store: store}

	_, alarms, _ := c.CollectTier(context.Background(), 3)
	if len(alarms) != 1 {
		t.Fatalf("alarms = %+v, want the cached alarm", alarms)
	}
}

func TestT3ReadsDevicesConcurrently(t *testing.T) {
	c, store, _ := newT3Collector(t, 4)
	dev := &fakeDevice{store: store, delay: 200 * time.Millisecond, answer: raisedAlarm}
	c.reader = dev

	start := time.Now()
	_, alarms, _ := c.CollectTier(context.Background(), 3)
	if took := time.Since(start); took > 600*time.Millisecond {
		t.Fatalf("4 devices took %s: the reads ran one after another", took)
	}
	if len(dev.reads) != 4 || len(alarms) != 4 {
		t.Fatalf("reads=%d alarms=%d, want 4 of each", len(dev.reads), len(alarms))
	}
}

func TestT1AndT2DoNotWaitOnTheDevice(t *testing.T) {
	c, store, _ := newT3Collector(t, 1)
	dev := &fakeDevice{store: store, answer: raisedAlarm}
	c.reader = dev
	for _, tier := range []int{1, 2} {
		if _, _, err := c.CollectTier(context.Background(), tier); err != nil {
			t.Fatalf("CollectTier(%d): %v", tier, err)
		}
	}
	if len(dev.reads) != 0 {
		t.Fatalf("T1/T2 read the device %d time(s); they read the cache only", len(dev.reads))
	}
}

const rsPower = "Device.Services.FAPService.1.CellConfig.LTE.RAN.RF.ReferenceSignalPower"

// TestSnapshotsReadDevicesConcurrently (#443-Z5): the agent has one worker loop, and a snapshot
// round that waited on each device in turn held it for up to 10 s per device, starving the T3 tick
// it shares the loop with. One round now costs about one device's wait.
func TestSnapshotsReadDevicesConcurrently(t *testing.T) {
	c, store, ids := newT3Collector(t, 4)
	dev := &fakeDevice{store: store, delay: 200 * time.Millisecond, answer: map[string]string{rsPower: "-10"}}
	c.reader = dev

	start := time.Now()
	got := c.Snapshots(context.Background(), ids)
	if took := time.Since(start); took > 600*time.Millisecond {
		t.Fatalf("4 devices took %s: the snapshot reads ran one after another", took)
	}
	for _, id := range ids {
		if got[id][rsPower] != "-10" {
			t.Fatalf("snapshot of %s = %v, want the fresh value", id, got[id])
		}
	}
}

func TestSnapshotFallsBackToTheCacheAndSkipsDevicesNeverOnboarded(t *testing.T) {
	c, store, ids := newT3Collector(t, 1)
	store.CacheParam(ids[0], rsPower, "-12")
	dev := &fakeDevice{store: store} // does not answer
	c.reader = dev

	got := c.Snapshots(context.Background(), []string{ids[0], "never-onboarded"})
	if got[ids[0]][rsPower] != "-12" {
		t.Fatalf("snapshot = %v, want the cached value", got[ids[0]])
	}
	if len(got["never-onboarded"]) != 0 || len(dev.reads) != 1 {
		t.Fatalf("a device never onboarded must not be read: reads=%v snapshot=%v", dev.reads, got["never-onboarded"])
	}
}
