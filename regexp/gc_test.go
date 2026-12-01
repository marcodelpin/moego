package regexp

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// collectUntil runs collections until cond holds or a deadline passes.
func collectUntil(cond func() bool) bool {
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		time.Sleep(time.Millisecond) // let finalizers run
		if cond() {
			return true
		}
	}
	return false
}

func TestEnginesReleasedWhenIdle(t *testing.T) {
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
	re := MustCompile(`\w+@\w+`)
	re.MatchString("a@b")
	e := re.c.eng.Load()
	for i := 0; i < 5; i++ {
		re.MatchString("x@y")
		runtime.GC()
		time.Sleep(time.Millisecond)
	}
	if re.c.eng.Load() != e {
		t.Fatal("engines released while in use")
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
	// The watch stops once a collection finds the engines idle.
	if !collectUntil(func() bool { return e.state.Load()&engWatched == 0 }) {
		t.Fatal("watch still armed after idle collections")
	}
	for i := 0; i < 3; i++ {
		runtime.GC()
		time.Sleep(time.Millisecond)
	}
	if re.c.eng.Load() != e {
		t.Fatal("engines released while idle state is kept")
	}
	if got := re.FindStringIndex(s); !equalInts(got, want) {
		t.Fatalf("after idle collections: FindStringIndex = %v, want %v", got, want)
	}
	if re.c.eng.Load() != e {
		t.Fatal("engines rebuilt while idle state is kept")
	}
}

// TestKeepIdleStateTurnedOff checks that engines kept while idle are
// released again after keeping is turned off and the pattern searches.
func TestKeepIdleStateTurnedOff(t *testing.T) {
	defer SetKeepIdleState(SetKeepIdleState(true))
	re := MustCompile(`[a-z]+#[0-9]+ off`)
	s := "see abc#42 off here"
	re.MatchString(s)
	e := re.c.eng.Load()
	if !collectUntil(func() bool { return e.state.Load()&engWatched == 0 }) {
		t.Fatal("watch still armed after idle collections")
	}
	SetKeepIdleState(false)
	if !re.MatchString(s) {
		t.Fatal("MatchString = false, want true")
	}
	if !collectUntil(func() bool { return re.c.eng.Load() == nil }) {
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
