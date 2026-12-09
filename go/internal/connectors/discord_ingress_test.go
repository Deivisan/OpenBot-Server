package connectors

import (
	"context"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/ingress"
)

// The hermetic seam tests: a real ingress.Ingress that is never
// Acquire'd (no socket, no dial) with AttachDiscordIngress bound
// to a fake transport registry (newDiscordTransportRegistry:
// fake DiscordCall + fake threads store + fake thread runner).
// Deliveries are driven through the socket's OnDiscordDelivery
// field, exactly as the ingress read loop would invoke it.

func TestAttachDiscordIngressNilNoop(t *testing.T) {
	r, _, _, _, _ := newDiscordTransportRegistry(t)
	r.AttachDiscordIngress(nil) // must not panic

	var nilRegistry *Registry
	nilRegistry.AttachDiscordIngress(nil)
	nilRegistry.AttachDiscordIngress(ingress.New(ingress.Config{}))

	// A nil registry's handler drops the delivery, never panics
	// in the read loop.
	nilRegistry.DiscordIngressHandler()(ingress.DiscordDelivery{GuildID: testDiscordGuildID, Kind: "message"})
}

func TestDiscordIngressAttachedMessageRunsTurnOnLinkThread(t *testing.T) {
	r, fake, legacy, threadRunner, threads := newDiscordTransportRegistry(t)
	ing := ingress.New(ingress.Config{})
	r.AttachDiscordIngress(ing)
	if ing.OnDiscordDelivery == nil {
		t.Fatal("AttachDiscordIngress did not set OnDiscordDelivery")
	}
	if r.DiscordReady == nil || r.DiscordCall == nil || r.DiscordCallWithFile == nil {
		t.Fatal("AttachDiscordIngress did not wire the Discord seams from the socket")
	}
	// The readiness seam is the socket's own check: a
	// never-connected socket has no session, so it reports false.
	if r.DiscordReady() {
		t.Fatal("DiscordReady on a never-connected ingress = true, want false (no session)")
	}
	// Attach binds the outbound seams to the socket; the test keeps
	// its fake call seam for the turn/reply assertions.
	r.DiscordCall = fake.call

	ing.OnDiscordDelivery(discordMessageDelivery(testDiscordGuildID, discordTestMessage()))

	waitFor(t, func() bool { return len(threadRunner.calls) == 1 })
	if threadRunner.calls[0].agentID != "agent-1" || threadRunner.calls[0].text != "hello @123" {
		t.Fatalf("turn call = %+v, want agent-1 / hello @123", threadRunner.calls[0])
	}
	if len(legacy.calls) != 0 {
		t.Fatalf("legacy turns = %d, want 0 (the thread runner serves it)", len(legacy.calls))
	}
	waitFor(t, func() bool { return len(threads.calls) == 1 })
	link := threads.calls[0]
	if link.ConnectionID != "discord:"+testDiscordGuildID || link.PlatformChannelID != testDiscordChannelID || link.ThreadKey != "m1" || link.IsDirect {
		t.Fatalf("link = %+v, want discord:G1 / C1 / m1 / not direct", link)
	}
	// Join the turn goroutine before the test ends (the answer
	// edits the working post).
	waitFor(t, func() bool { return len(fake.callsFor("editMessage")) == 1 })
}

func TestDiscordIngressHandlerReturnsWhileTurnRuns(t *testing.T) {
	r, fake, _, _, _ := newDiscordTransportRegistry(t)
	// Replace the thread runner with one that blocks until
	// released: the ingress handler must return at once (goroutine
	// off the read loop, like Telegram), never stall the socket
	// behind a running turn.
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	r.TurnRunnerToThread = func(_ context.Context, agentID, threadID, text string, draftIDs []string) (string, string, string, error) {
		started <- struct{}{}
		<-release
		return "turn-1", "the answer", "completed", nil
	}
	ing := ingress.New(ingress.Config{})
	r.AttachDiscordIngress(ing)
	r.DiscordCall = fake.call

	done := make(chan struct{})
	go func() {
		defer close(done)
		ing.OnDiscordDelivery(discordMessageDelivery(testDiscordGuildID, discordTestMessage()))
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("discord ingress handler blocked on the turn; want a goroutine off the read loop")
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("turn never started")
	}
	close(release)
	// Join the turn goroutine before the test ends.
	waitFor(t, func() bool { return len(fake.callsFor("editMessage")) == 1 })
}

func TestDiscordIngressUnknownGuildDroppedHonestly(t *testing.T) {
	r, _, legacy, threadRunner, _ := newDiscordTransportRegistry(t)
	handler := r.DiscordIngressHandler()
	handler(discordMessageDelivery("G9", discordTestMessage()))
	// The delivery is recorded (bounded record, no body) even
	// though the guild is unknown and dropped.
	waitFor(t, func() bool { return len(r.DiscordDeliveries()) == 1 })
	got := r.DiscordDeliveries()
	if got[0].GuildID != "G9" || got[0].Kind != "message" {
		t.Fatalf("recorded deliveries = %+v, want one G9/message record", got)
	}
	time.Sleep(50 * time.Millisecond)
	if len(threadRunner.calls) != 0 || len(legacy.calls) != 0 {
		t.Fatalf("turns = %d thread / %d legacy, want 0 for an unknown guild", len(threadRunner.calls), len(legacy.calls))
	}
}
