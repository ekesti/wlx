//go:build linux

// Package loop provides an epoll-based Wayland event loop driving a wlx.Transport
// alongside thread-safe task posting, coalesced signaling, and monotonic timers.
package loop

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"ekesti.dev/wlx"
	"golang.org/x/sys/unix"
)

const (
	tagWayland int32 = 1
	tagWake    int32 = 2
	tagTimer0  int32 = 16
)

// Timer is a monotonic timerfd registered with a Loop.
type Timer struct {
	mu        sync.Mutex
	fd        int
	tag       int32
	gen       uint64
	armed     bool
	repeating bool
	onTick    func()
}

// Arm configures t to fire after delay and repeat every interval.
// If interval <= 0, t fires once after delay.
// Both positive durations are clamped to at least 1µs because Linux
// timerfd_settime treats a zero Value as disarming the timer.
func (t *Timer) Arm(delay, interval time.Duration) {
	if t == nil {
		return
	}
	if delay < time.Microsecond {
		delay = time.Microsecond
	}
	var iv unix.Timespec
	if interval > 0 {
		if interval < time.Microsecond {
			interval = time.Microsecond
		}
		iv = unix.NsecToTimespec(interval.Nanoseconds())
	}
	spec := unix.ItimerSpec{
		Value:    unix.NsecToTimespec(delay.Nanoseconds()),
		Interval: iv,
	}
	t.mu.Lock()
	t.gen++
	if t.fd >= 0 {
		if err := unix.TimerfdSettime(t.fd, 0, &spec, nil); err == nil {
			t.armed = true
			t.repeating = interval > 0
		} else {
			t.armed = false
			t.repeating = false
		}
	}
	t.mu.Unlock()
}

// ArmOnce arms t to fire once after delay.
func (t *Timer) ArmOnce(delay time.Duration) {
	t.Arm(delay, 0)
}

// Disarm cancels any pending expiration on t.
func (t *Timer) Disarm() {
	if t == nil {
		return
	}
	var zero unix.ItimerSpec
	t.mu.Lock()
	t.gen++
	t.armed = false
	t.repeating = false
	if t.fd >= 0 {
		_ = unix.TimerfdSettime(t.fd, 0, &zero, nil)
	}
	t.mu.Unlock()
}

func (t *Timer) armedGen() (uint64, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.fd < 0 || !t.armed {
		if t.fd >= 0 {
			var buf [8]byte
			_, _ = unix.Read(t.fd, buf[:])
		}
		return 0, false
	}
	return t.gen, true
}

func (t *Timer) consumeIfCurrent(expectedGen uint64) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.fd < 0 || !t.armed || t.gen != expectedGen {
		return false
	}
	var buf [8]byte
	n, err := unix.Read(t.fd, buf[:])
	if err != nil || n != 8 {
		return false
	}
	if !t.repeating {
		t.armed = false
	}
	return true
}

func (t *Timer) close() {
	t.mu.Lock()
	t.gen++
	t.armed = false
	t.repeating = false
	fd := t.fd
	t.fd = -1
	t.mu.Unlock()
	if fd >= 0 {
		_ = unix.Close(fd)
	}
}

// Loop drives a wlx.Transport via Linux epoll alongside posted closures,
// coalesced Signal callbacks, and monotonic Timers.
type Loop struct {
	conn     wlx.Transport
	wlfd     int
	epfd     int
	wakeMu   sync.Mutex
	wakefd   int
	signaled atomic.Bool
	quit     atomic.Bool
	mu       sync.Mutex
	tasks    []func()
	timers   map[int32]*Timer
	nextTag  int32
	onSignal func()
	mainTID  int
}

// New creates a Loop attached to conn. The calling OS thread is recorded as the
// main thread (call runtime.LockOSThread beforehand if using IsMainThread).
// onSignal, if non-nil, is invoked on the loop thread whenever Signal() is called.
func New(conn wlx.Transport, onSignal func()) (*Loop, error) {
	if conn == nil {
		return nil, fmt.Errorf("wlx/loop: nil transport")
	}
	wlfd := conn.DisplayFD()
	if wlfd < 0 {
		return nil, fmt.Errorf("wlx/loop: invalid display fd %d", wlfd)
	}
	l := &Loop{
		conn:     conn,
		wlfd:     wlfd,
		epfd:     -1,
		wakefd:   -1,
		timers:   map[int32]*Timer{},
		nextTag:  tagTimer0,
		onSignal: onSignal,
		mainTID:  unix.Gettid(),
	}
	ok := false
	defer func() {
		if !ok {
			l.Close()
		}
	}()

	var err error
	if l.epfd, err = unix.EpollCreate1(unix.EPOLL_CLOEXEC); err != nil {
		return nil, fmt.Errorf("wlx/loop: epoll_create1: %w", err)
	}
	if l.wakefd, err = unix.Eventfd(0, unix.EFD_NONBLOCK|unix.EFD_CLOEXEC); err != nil {
		return nil, fmt.Errorf("wlx/loop: eventfd: %w", err)
	}
	if err := unix.EpollCtl(l.epfd, unix.EPOLL_CTL_ADD, wlfd, &unix.EpollEvent{
		Events: unix.EPOLLIN,
		Fd:     tagWayland,
	}); err != nil {
		return nil, fmt.Errorf("wlx/loop: epoll_ctl wlfd: %w", err)
	}
	if err := unix.EpollCtl(l.epfd, unix.EPOLL_CTL_ADD, l.wakefd, &unix.EpollEvent{
		Events: unix.EPOLLIN,
		Fd:     tagWake,
	}); err != nil {
		return nil, fmt.Errorf("wlx/loop: epoll_ctl wakefd: %w", err)
	}
	ok = true
	return l, nil
}

// AddTimer creates a new monotonic timer registered with l whose onTick callback
// runs on the loop thread when the timer expires.
func (l *Loop) AddTimer(onTick func()) (*Timer, error) {
	if l == nil {
		return nil, fmt.Errorf("wlx/loop: loop is closed")
	}
	l.mu.Lock()
	closed := l.epfd < 0
	l.mu.Unlock()
	if closed {
		return nil, fmt.Errorf("wlx/loop: loop is closed")
	}
	fd, err := unix.TimerfdCreate(unix.CLOCK_MONOTONIC, unix.TFD_NONBLOCK|unix.TFD_CLOEXEC)
	if err != nil {
		return nil, fmt.Errorf("wlx/loop: timerfd_create: %w", err)
	}
	l.mu.Lock()
	if l.epfd < 0 {
		l.mu.Unlock()
		_ = unix.Close(fd)
		return nil, fmt.Errorf("wlx/loop: loop is closed")
	}
	tag := l.nextTag
	l.nextTag++
	t := &Timer{fd: fd, tag: tag, onTick: onTick}
	if err := unix.EpollCtl(l.epfd, unix.EPOLL_CTL_ADD, fd, &unix.EpollEvent{
		Events: unix.EPOLLIN,
		Fd:     tag,
	}); err != nil {
		l.mu.Unlock()
		_ = unix.Close(fd)
		return nil, fmt.Errorf("wlx/loop: epoll_ctl timerfd: %w", err)
	}
	l.timers[tag] = t
	l.mu.Unlock()
	return t, nil
}

// RemoveTimer unregisters and closes a timer previously created by AddTimer.
func (l *Loop) RemoveTimer(t *Timer) {
	if l == nil || t == nil {
		return
	}
	l.mu.Lock()
	cur, ok := l.timers[t.tag]
	if !ok || cur != t {
		l.mu.Unlock()
		return
	}
	delete(l.timers, t.tag)
	epfd := l.epfd
	t.mu.Lock()
	tfd := t.fd
	t.fd = -1
	t.armed = false
	t.repeating = false
	t.gen++
	t.mu.Unlock()
	if epfd >= 0 && tfd >= 0 {
		_ = unix.EpollCtl(epfd, unix.EPOLL_CTL_DEL, tfd, nil)
	}
	l.mu.Unlock()
	if tfd >= 0 {
		_ = unix.Close(tfd)
	}
}

// Close releases epoll, eventfd, and all registered timerfds.
// It does not close the underlying wlx.Transport.
func (l *Loop) Close() {
	if l == nil {
		return
	}
	l.mu.Lock()
	epfd := l.epfd
	l.epfd = -1
	timers := l.timers
	l.timers = nil
	l.mu.Unlock()
	for _, t := range timers {
		t.close()
	}
	l.wakeMu.Lock()
	if l.wakefd >= 0 {
		_ = unix.Close(l.wakefd)
		l.wakefd = -1
	}
	l.wakeMu.Unlock()
	if epfd >= 0 {
		_ = unix.Close(epfd)
	}
}

func (l *Loop) epollFD() int {
	l.mu.Lock()
	fd := l.epfd
	l.mu.Unlock()
	return fd
}

func (l *Loop) setWaylandEvents(events uint32) {
	l.mu.Lock()
	if l.epfd >= 0 {
		_ = unix.EpollCtl(l.epfd, unix.EPOLL_CTL_MOD, l.wlfd, &unix.EpollEvent{
			Events: events,
			Fd:     tagWayland,
		})
	}
	l.mu.Unlock()
}

// IsMainThread reports whether the caller is running on the OS thread that created l.
func (l *Loop) IsMainThread() bool {
	if l == nil {
		return unix.Gettid() == unix.Getpid()
	}
	return unix.Gettid() == l.mainTID
}

// Wake interrupts a blocked Step/Run call. Safe from any goroutine.
func (l *Loop) Wake() {
	if l == nil {
		return
	}
	l.wakeMu.Lock()
	if l.wakefd >= 0 {
		var one uint64 = 1
		_, _ = unix.Write(l.wakefd, unsafe.Slice((*byte)(unsafe.Pointer(&one)), 8))
	}
	l.wakeMu.Unlock()
}

// Post queues fn to run on the loop thread and wakes the loop. Safe from any goroutine.
func (l *Loop) Post(fn func()) {
	if l == nil || fn == nil {
		return
	}
	l.mu.Lock()
	l.tasks = append(l.tasks, fn)
	l.mu.Unlock()
	l.Wake()
}

// Signal marks the coalesced signal callback dirty and wakes the loop. Safe from any goroutine.
func (l *Loop) Signal() {
	if l == nil {
		return
	}
	l.signaled.Store(true)
	l.Wake()
}

// Quit requests Run to exit and wakes the loop. Safe from any goroutine.
func (l *Loop) Quit() {
	if l == nil {
		return
	}
	l.quit.Store(true)
	l.Wake()
}

// Quitting reports whether Quit has been called.
func (l *Loop) Quitting() bool {
	return l != nil && l.quit.Load()
}

// Run repeatedly calls Step until Quit is called or Step returns an error.
func (l *Loop) Run() error {
	for !l.quit.Load() {
		if err := l.Step(); err != nil {
			return err
		}
	}
	return nil
}

// Step performs one Wayland + task + timer iteration.
// Pending Go tasks are drained before polling, and the epoll wait uses timeout 0
// when tasks ran or arrived so sustained Go work never starves compositor events.
func (l *Loop) Step() error {
	if l == nil || l.conn == nil {
		return wlx.ErrDestroyed
	}
	epfd := l.epollFD()
	if epfd < 0 {
		return wlx.ErrDestroyed
	}

	didTasks := l.drainTasks()
	ready, err := l.conn.PrepareRead()
	if err != nil {
		return fmt.Errorf("wlx/loop: prepare_read: %w", err)
	}
	if !ready {
		if err := l.conn.DispatchPending(); err != nil {
			return fmt.Errorf("wlx/loop: dispatch_pending: %w", err)
		}
		l.drainTasks()
		if err := l.conn.TryFlush(); err != nil && !errors.Is(err, unix.EAGAIN) {
			return fmt.Errorf("wlx/loop: flush: %w", err)
		}
		return nil
	}

	wantWrite := false
	if err := l.conn.TryFlush(); err != nil {
		if errors.Is(err, unix.EAGAIN) {
			wantWrite = true
			l.setWaylandEvents(unix.EPOLLIN | unix.EPOLLOUT)
		} else {
			l.conn.CancelRead()
			return fmt.Errorf("wlx/loop: flush: %w", err)
		}
	}

	timeout := -1
	if didTasks || l.hasPendingTasks() || l.quit.Load() {
		timeout = 0
	}
	epfd = l.epollFD()
	if epfd < 0 {
		l.conn.CancelRead()
		return wlx.ErrDestroyed
	}
	var events [16]unix.EpollEvent
	n, err := unix.EpollWait(epfd, events[:], timeout)
	if wantWrite {
		l.setWaylandEvents(unix.EPOLLIN)
	}
	if err != nil {
		l.conn.CancelRead()
		if errors.Is(err, unix.EINTR) {
			return nil
		}
		return fmt.Errorf("wlx/loop: epoll_wait: %w", err)
	}

	type pendingTimer struct {
		timer *Timer
		gen   uint64
	}
	wlReadable := false
	var pendingTimers []pendingTimer
	for i := range n {
		tag := events[i].Fd
		switch {
		case tag == tagWayland:
			if events[i].Events&^unix.EPOLLOUT != 0 {
				wlReadable = true
			}
		case tag == tagWake:
			l.drainWake()
		case tag >= tagTimer0:
			if t := l.timerForTag(tag); t != nil {
				if gen, ok := t.armedGen(); ok {
					pendingTimers = append(pendingTimers, pendingTimer{timer: t, gen: gen})
				}
			}
		}
	}

	if wlReadable {
		if err := l.conn.ReadEvents(); err != nil {
			return fmt.Errorf("wlx/loop: read_events: %w", err)
		}
		if err := l.conn.DispatchPending(); err != nil {
			return fmt.Errorf("wlx/loop: dispatch_pending: %w", err)
		}
	} else {
		l.conn.CancelRead()
	}

	for _, pt := range pendingTimers {
		if pt.timer.consumeIfCurrent(pt.gen) && pt.timer.onTick != nil {
			pt.timer.onTick()
		}
	}
	l.drainTasks()
	if err := l.conn.TryFlush(); err != nil && !errors.Is(err, unix.EAGAIN) {
		return fmt.Errorf("wlx/loop: flush: %w", err)
	}
	return nil
}

func (l *Loop) timerForTag(tag int32) *Timer {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.timers == nil {
		return nil
	}
	return l.timers[tag]
}

func (l *Loop) drainWake() {
	l.wakeMu.Lock()
	if l.wakefd >= 0 {
		var buf [8]byte
		_, _ = unix.Read(l.wakefd, buf[:])
	}
	l.wakeMu.Unlock()
}

func (l *Loop) hasPendingTasks() bool {
	if l.signaled.Load() {
		return true
	}
	l.mu.Lock()
	n := len(l.tasks)
	l.mu.Unlock()
	return n > 0
}

func (l *Loop) drainTasks() bool {
	didWork := false
	if l.signaled.Swap(false) && l.onSignal != nil {
		l.onSignal()
		didWork = true
	}
	l.mu.Lock()
	batch := l.tasks
	l.tasks = nil
	l.mu.Unlock()
	for _, fn := range batch {
		fn()
		didWork = true
	}
	if l.signaled.Swap(false) && l.onSignal != nil {
		l.onSignal()
		didWork = true
	}
	return didWork
}
