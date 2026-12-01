package regexp

import (
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// quiesce turns the compile cache and automatic collections off for a test
// that drives the watch of a fresh pattern by hand, and restores both. With
// no collection the armed watches never fire on their own, and with no
// cache every pattern the test compiles has a core of its own.
func quiesce(t *testing.T) {
	prevCache := SetCacheSize(0)
	prevGC := debug.SetGCPercent(-1)
	t.Cleanup(func() {
		debug.SetGCPercent(prevGC)
		SetCacheSize(prevCache)
	})
}

// fire runs what the finalizer of the armed watch of the engines e of re
// runs after a collection.
func fire(re *Regexp, e *engines) { (&gcWatch{re.c, e}).collected() }

// wantState fails the test unless the engines of re are e in state want.
func wantState(t *testing.T, re *Regexp, e *engines, want uint32, when string) {
	t.Helper()
	if got := re.c.eng.Load(); got != e {
		t.Fatalf("%s: engines %p, want %p", when, got, e)
	}
	if got := e.state.Load(); got != want {
		t.Fatalf("%s: state %b, want %b", when, got, want)
	}
}

// TestKeepIdleStateTurnedOffAfterKeptSearch checks that engines whose watch
// stopped while idle state was kept, and that searched again before keeping
// was turned off, are released once keeping is off and they go idle: both
// when the next search uses them and when every later search is rejected
// before it reaches them.
func TestKeepIdleStateTurnedOffAfterKeptSearch(t *testing.T) {
	quiesce(t)
	defer SetKeepIdleState(SetKeepIdleState(false))
	const s = "see abc#42 off here"
	for _, tc := range []struct {
		name     string
		after    func(*Regexp) bool
		weakOnly bool // needs the weak pointers of Go 1.24
	}{
		{"engine search", func(re *Regexp) bool { return re.MatchString(s) }, false},
		{"rejected search", func(re *Regexp) bool { return !re.MatchString("") }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.weakOnly && !trackStopped {
				t.Skip("before Go 1.24 only a search that uses the engines watches them again")
			}
			SetKeepIdleState(true)
			re := MustCompile(`[a-z]+#[0-9]+ off`)
			if !re.MatchString(s) {
				t.Fatal("MatchString = false, want true")
			}
			e := re.c.eng.Load()
			wantState(t, re, e, engUsed|engWatched, "built")
			fire(re, e)
			wantState(t, re, e, engWatched, "used, then collected")
			fire(re, e)
			wantState(t, re, e, keptState, "idle while kept")
			if !re.MatchString(s) {
				t.Fatal("MatchString = false, want true")
			}
			wantState(t, re, e, keptState|engUsed, "searched while kept")
			SetKeepIdleState(false)
			if !tc.after(re) {
				t.Fatal("search after keeping was turned off: wrong result")
			}
			if e.state.Load()&engWatched == 0 {
				t.Fatalf("no watch armed after keeping was turned off: state %b", e.state.Load())
			}
			fire(re, e)
			wantState(t, re, e, engWatched, "used, then collected with keeping off")
			fire(re, e)
			if re.c.eng.Load() != nil {
				t.Fatal("engines still held after keeping was turned off")
			}
		})
	}
}

// collectUntil runs collections until cond holds or a deadline passes. Only
// the end-to-end tests, which check that the runtime runs the watches, use
// it; the others drive the watches by hand. Finalizers run on a goroutine
// of their own after a collection, so it polls cond rather than assuming
// that they have run.
func collectUntil(cond func() bool) bool {
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if cond() {
			return true
		}
		time.Sleep(time.Millisecond)
	}
	return false
}

// TestEnginesReleasedWhenIdle checks end to end that the runtime runs the
// watch of a fresh pattern and that it releases idle engines.
func TestEnginesReleasedWhenIdle(t *testing.T) {
	defer SetCacheSize(SetCacheSize(0))
	re := MustCompile(`[a-z]+@[a-z]+\.com`)
	s := "write to bob@example.com today"
	want := []int{9, 24}
	if got := re.FindStringIndex(s); !equalInts(got, want) {
		t.Fatalf("FindStringIndex = %v, want %v", got, want)
	}
	if re.c.eng.Load() == nil {
		t.Fatal("engines not built")
	}
	if !collectUntil(func() bool { return re.c.eng.Load() == nil }) {
		t.Fatal("engines still held after idle collections")
	}
	if got := re.FindStringIndex(s); !equalInts(got, want) {
		t.Fatalf("after release: FindStringIndex = %v, want %v", got, want)
	}
	if re.c.eng.Load() == nil {
		t.Fatal("engines not rebuilt")
	}
}

func TestEnginesKeptWhileUsed(t *testing.T) {
	quiesce(t)
	re := MustCompile(`\w+@\w+`)
	re.MatchString("a@b")
	e := re.c.eng.Load()
	wantState(t, re, e, engUsed|engWatched, "built")
	for i := 0; i < 5; i++ {
		re.MatchString("x@y")
		fire(re, e)
		wantState(t, re, e, engWatched, "used, then collected")
	}
	fire(re, e)
	if re.c.eng.Load() != nil {
		t.Fatal("engines still held after an idle collection")
	}
}

// TestEnginesConcurrentGC searches from several goroutines while
// collections release and rebuild the engines.
func TestEnginesConcurrentGC(t *testing.T) { testConcurrentGC(t, false) }

// TestKeepIdleStateConcurrentGC is TestEnginesConcurrentGC with keeping idle
// state switched on and off between collections.
func TestKeepIdleStateConcurrentGC(t *testing.T) {
	defer SetKeepIdleState(SetKeepIdleState(false))
	testConcurrentGC(t, true)
}

func testConcurrentGC(t *testing.T, toggleKeep bool) {
	pats := []string{`[a-z]+@[a-z]+\.com`, `(?i)error|warn`, `\b\d{3}-\d{4}\b`, `x[^y]*y$`}
	in := "Error: call 555-1234 or mail bob@example.com; warn x..y"
	var res []string
	for _, p := range pats {
		res = append(res, sprint(MustCompile(p).FindAllStringIndex(in, -1)))
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				if toggleKeep {
					SetKeepIdleState(!SetKeepIdleState(false))
				}
				runtime.GC()
			}
		}
	}()
	var errs sync.Map
	var work sync.WaitGroup
	for g := 0; g < 4; g++ {
		work.Add(1)
		go func() {
			defer work.Done()
			res2 := make([]*Regexp, len(pats))
			for i, p := range pats {
				res2[i] = MustCompile(p)
			}
			for k := 0; k < 2000; k++ {
				i := k % len(pats)
				if got := sprint(res2[i].FindAllStringIndex(in, -1)); got != res[i] {
					errs.Store(pats[i], [2]string{got, res[i]})
				}
			}
		}()
	}
	work.Wait()
	close(stop)
	wg.Wait()
	errs.Range(func(k, v any) bool {
		t.Errorf("%s: got/want %v", k, v)
		return true
	})
}

func TestKeepIdleStateDefault(t *testing.T) {
	prev := SetKeepIdleState(true)
	defer SetKeepIdleState(prev)
	if prev {
		t.Fatal("idle state kept by default")
	}
	if !SetKeepIdleState(true) {
		t.Fatal("SetKeepIdleState did not return the previous setting")
	}
}

func TestKeepIdleStateKeepsEngines(t *testing.T) {
	quiesce(t)
	defer SetKeepIdleState(SetKeepIdleState(true))
	re := MustCompile(`[a-z]+#[0-9]+ kept`)
	s := "see abc#42 kept here"
	want := []int{4, 15}
	if got := re.FindStringIndex(s); !equalInts(got, want) {
		t.Fatalf("FindStringIndex = %v, want %v", got, want)
	}
	e := re.c.eng.Load()
	if e == nil {
		t.Fatal("engines not built")
	}
	wantState(t, re, e, engUsed|engWatched, "built")
	fire(re, e)
	wantState(t, re, e, engWatched, "used, then collected")
	// The watch stops once a collection finds the engines idle, and with
	// no watch armed no later collection can release them.
	fire(re, e)
	wantState(t, re, e, keptState, "idle while kept")
	if got := re.FindStringIndex(s); !equalInts(got, want) {
		t.Fatalf("after idle collections: FindStringIndex = %v, want %v", got, want)
	}
	wantState(t, re, e, keptState|engUsed, "searched while kept")
}

// TestKeepIdleStateFastPath pins how searches of kept engines reach touch.
// From Go 1.24 on, the state engines take when their watch stops because
// idle state is kept passes the one test of touch, so later searches take
// the fast path and leave the state as it is, and turning keeping off still
// arms a watch. Before Go 1.24 that state fails the test, so the next
// search reaches touchSlow, the only place that can arm the watch again.
func TestKeepIdleStateFastPath(t *testing.T) {
	quiesce(t)
	defer SetKeepIdleState(SetKeepIdleState(true))
	if !touchDone(engUsed | engWatched) {
		t.Fatal("used and watched engines fail touchDone")
	}
	for _, s := range []uint32{0, engUsed, engWatched, engKept} {
		if touchDone(s) {
			t.Fatalf("state %b passes touchDone, want touchSlow", s)
		}
	}
	re := MustCompile(`[a-z]+#[0-9]+ fast`)
	s := "see abc#42 fast here"
	re.MatchString(s)
	e := re.c.eng.Load()
	fire(re, e)
	fire(re, e)
	wantState(t, re, e, keptState, "idle while kept")
	if got := touchDone(e.state.Load()); got != trackStopped {
		t.Fatalf("kept engines pass touchDone = %v, want %v", got, trackStopped)
	}
	for i := 0; i < 3; i++ {
		if !re.MatchString(s) {
			t.Fatal("MatchString = false, want true")
		}
	}
	wantState(t, re, e, keptState|engUsed, "searched while kept")
	SetKeepIdleState(false)
	if !re.MatchString(s) {
		t.Fatal("MatchString = false, want true")
	}
	wantState(t, re, e, engUsed|engWatched, "searched after keeping was turned off")
	fire(re, e)
	fire(re, e)
	if re.c.eng.Load() != nil {
		t.Fatal("engines still held after keeping was turned off")
	}
}

// TestKeepIdleStateTurnedOff checks that engines kept while idle are
// released again after keeping is turned off and the pattern searches.
func TestKeepIdleStateTurnedOff(t *testing.T) {
	quiesce(t)
	defer SetKeepIdleState(SetKeepIdleState(true))
	re := MustCompile(`[a-z]+#[0-9]+ off`)
	s := "see abc#42 off here"
	re.MatchString(s)
	e := re.c.eng.Load()
	fire(re, e)
	fire(re, e)
	wantState(t, re, e, keptState, "idle while kept")
	SetKeepIdleState(false)
	if !re.MatchString(s) {
		t.Fatal("MatchString = false, want true")
	}
	wantState(t, re, e, engUsed|engWatched, "searched after keeping was turned off")
	fire(re, e)
	wantState(t, re, e, engWatched, "used, then collected")
	fire(re, e)
	if re.c.eng.Load() != nil {
		t.Fatal("engines still held after keeping was turned off")
	}
}

// TestKeepIdleStateReleasesPattern checks that kept engines do not keep an
// unreachable pattern alive. The compile cache, which holds the patterns
// it admits, is off.
func TestKeepIdleStateReleasesPattern(t *testing.T) {
	defer SetKeepIdleState(SetKeepIdleState(true))
	defer SetCacheSize(SetCacheSize(0))
	var gone atomic.Bool
	func() {
		re := MustCompile(`[a-z]+#[0-9]+ gone`)
		re.MatchString("see abc#42 gone here")
		if re.c.eng.Load() == nil {
			t.Fatal("engines not built")
		}
		runtime.SetFinalizer(re, func(*Regexp) { gone.Store(true) })
	}()
	if !collectUntil(gone.Load) {
		t.Fatal("pattern with kept engines never became unreachable")
	}
}

func equalInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func sprint(m [][]int) string {
	b := []byte{}
	for _, x := range m {
		for _, v := range x {
			b = append(b, byte('0'+v/10), byte('0'+v%10), ',')
		}
		b = append(b, ';')
	}
	return string(b)
}
