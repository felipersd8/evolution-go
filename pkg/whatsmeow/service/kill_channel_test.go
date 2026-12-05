package whatsmeow_service

import (
	"sync"
	"testing"

	"go.mau.fi/whatsmeow"

	"github.com/evolution-foundation/evolution-go/pkg/config"
	logger_wrapper "github.com/evolution-foundation/evolution-go/pkg/logger"
)

const testInstance = "instance-1"

type killFixture struct {
	svc     whatsmeowService
	clients map[string]*whatsmeow.Client
	mycli   map[string]*MyClient
	kills   map[string](chan bool)
	logs    *logger_wrapper.LoggerManager
}

func newKillFixture(t *testing.T) *killFixture {
	t.Helper()
	logs := logger_wrapper.NewLoggerManager(&config.Config{LogDirectory: t.TempDir()})
	f := &killFixture{
		clients: map[string]*whatsmeow.Client{},
		mycli:   map[string]*MyClient{},
		kills:   map[string](chan bool){},
		logs:    logs,
	}
	f.svc = whatsmeowService{
		clientPointer:   f.clients,
		myClientPointer: f.mycli,
		killChannel:     f.kills,
		loggerWrapper:   logs,
	}
	return f
}

func (f *killFixture) newMyClient() *MyClient {
	return &MyClient{
		userID:          testInstance,
		clientPointer:   f.clients,
		myClientPointer: f.mycli,
		killChannel:     f.kills,
		loggerWrapper:   f.logs,
		done:            make(chan struct{}),
	}
}

func TestTrySendKill(t *testing.T) {
	ch := make(chan bool, 1)
	if !trySendKill(ch) {
		t.Fatal("first send on an empty buffered channel must succeed")
	}
	if trySendKill(ch) {
		t.Fatal("second send must not block and must report false while a kill is pending")
	}

	closed := make(chan bool, 1)
	close(closed)
	if trySendKill(closed) {
		t.Fatal("send on a closed channel must report false")
	}
	if trySendKill(nil) {
		t.Fatal("send on a nil channel must report false, not block")
	}
}

// A client that has been replaced must not be able to kill the new session:
// this is how an old client's QR timeout used to tear down a fresh pairing.
func TestSignalKillOnlyFromCurrentClient(t *testing.T) {
	f := newKillFixture(t)
	stale := f.newMyClient()
	current := f.newMyClient()
	f.mycli[testInstance] = current
	f.kills[testInstance] = make(chan bool, 1)

	stale.signalKill("QR timeout")
	if len(f.kills[testInstance]) != 0 {
		t.Fatal("a superseded client sent a kill")
	}

	current.signalKill("QR timeout")
	if len(f.kills[testInstance]) != 1 {
		t.Fatal("the current client's kill was not delivered")
	}

	// A second kill while one is pending is dropped instead of blocking.
	current.signalKill("LoggedOut")
	if len(f.kills[testInstance]) != 1 {
		t.Fatal("a pending kill was duplicated")
	}
}

func TestSignalKillOnClosedChannelDoesNotPanic(t *testing.T) {
	f := newKillFixture(t)
	current := f.newMyClient()
	f.mycli[testInstance] = current
	ch := make(chan bool, 1)
	close(ch)
	f.kills[testInstance] = ch

	current.signalKill("LoggedOut") // must not panic
}

func TestIsCurrentClient(t *testing.T) {
	f := newKillFixture(t)
	a := f.newMyClient()
	b := f.newMyClient()

	if a.isCurrent() {
		t.Fatal("no client registered, a must not be current")
	}
	f.mycli[testInstance] = a
	if !a.isCurrent() || b.isCurrent() {
		t.Fatal("only a must be current")
	}
	f.mycli[testInstance] = b
	if a.isCurrent() || !b.isCurrent() {
		t.Fatal("after replacement only b must be current")
	}
}

// Retiring an old client must leave a newer client's entries untouched.
func TestReleaseClientKeepsNewerEntries(t *testing.T) {
	f := newKillFixture(t)
	oldClient, newClient := &whatsmeow.Client{}, &whatsmeow.Client{}
	oldMy, newMy := f.newMyClient(), f.newMyClient()
	f.clients[testInstance] = newClient
	f.mycli[testInstance] = newMy

	f.svc.releaseClient(testInstance, oldClient, oldMy)
	if f.clients[testInstance] != newClient || f.mycli[testInstance] != newMy {
		t.Fatal("releasing an old client removed the newer client's entries")
	}

	f.svc.releaseClient(testInstance, newClient, newMy)
	if _, ok := f.clients[testInstance]; ok {
		t.Fatal("clientPointer entry not released")
	}
	if _, ok := f.mycli[testInstance]; ok {
		t.Fatal("myClientPointer entry not released")
	}
}

func TestOwnAndFollowKillChannel(t *testing.T) {
	f := newKillFixture(t)

	mine := f.svc.ownKillChannel(testInstance)
	if mine == nil || cap(mine) != 1 || f.kills[testInstance] != mine {
		t.Fatal("ownKillChannel must register a buffered channel")
	}
	if f.svc.ownKillChannel(testInstance) != mine {
		t.Fatal("ownKillChannel must reuse the registered channel")
	}

	// The instance service deleted the entry: the loop registers its own again.
	delete(f.kills, testInstance)
	if got := f.svc.followKillChannel(testInstance, mine); got != mine || f.kills[testInstance] != mine {
		t.Fatal("followKillChannel must re-register the loop's channel")
	}

	// StartInstance swapped in a new channel: the loop follows it.
	swapped := make(chan bool, 1)
	f.kills[testInstance] = swapped
	if got := f.svc.followKillChannel(testInstance, mine); got != swapped {
		t.Fatal("followKillChannel must follow a swapped channel")
	}
}

func TestStopBackgroundIsIdempotent(t *testing.T) {
	f := newKillFixture(t)
	m := f.newMyClient()
	m.stopBackground()
	m.stopBackground()
	select {
	case <-m.done:
	default:
		t.Fatal("done must be closed")
	}
}

// The guarded paths may run from many goroutines at once (event handler,
// QR goroutine, StartClient loops). Run with -race.
func TestGuardedMapAccessIsConcurrencySafe(t *testing.T) {
	f := newKillFixture(t)
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m := f.newMyClient()
			c := &whatsmeow.Client{}
			mapsMu.Lock()
			f.clients[testInstance] = c
			f.mycli[testInstance] = m
			mapsMu.Unlock()
			ch := f.svc.ownKillChannel(testInstance)
			m.signalKill("test")
			_ = m.isCurrent()
			_ = f.svc.followKillChannel(testInstance, ch)
			f.svc.releaseClient(testInstance, c, m)
		}()
	}
	wg.Wait()
}
