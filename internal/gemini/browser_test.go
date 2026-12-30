package gemini

import (
	"context"
	"errors"
	"github.com/Mag1cFall/Gemini-Web2API/internal/browserchat"
	"testing"
)

type browserFixture struct {
	email string
	fail  bool
}

func (b *browserFixture) Inspect(context.Context) (browserchat.Identity, error) {
	return browserchat.Identity{Email: b.email, Enterprise: true, Models: []browserchat.Model{{ID: "gemini-neon", Name: "Neon"}}}, nil
}
func (b *browserFixture) Chat(ctx context.Context, email, model, prompt string, update func(string) error) error {
	if b.fail {
		return browserchat.ErrLoginRequired
	}
	if email != b.email || model != "gemini-neon" || prompt != "test" {
		return errors.New("unexpected routing")
	}
	for _, text := range []string{"first", "first", "first second"} {
		if err := update(text); err != nil {
			return err
		}
	}
	return nil
}
func TestBrowserTextRoute(t *testing.T) {
	b := &browserFixture{email: "test@example.test"}
	c := &Client{expectedEmail: b.email, browser: b}
	if err := c.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if c.Tier() != "enterprise" || len(c.Models()) != 1 || !c.Models()[0].TextOnly {
		t.Fatal("unexpected model catalog")
	}
	if _, err := c.FetchUsage(t.Context()); !errors.Is(err, ErrUsageUnavailable) {
		t.Fatal(err)
	}
	req := GenerateRequest{Model: "gemini-neon", Prompt: "test"}
	var body string
	var complete bool
	yield := func(e Event) error {
		if e.Kind == EventDone {
			complete = true
		}
		if e.Kind == EventText {
			body += e.Delta
		}
		return nil
	}
	if err := c.Stream(t.Context(), req, yield); err != nil || !complete || body != "first second" {
		t.Fatalf("%q %v %v", body, complete, err)
	}
	b.fail = true
	if err := c.Stream(t.Context(), req, yield); !IsAuthenticationError(err) {
		t.Fatal("session expiry not recognized")
	}
	b.email = "other@example.test"
	if err := c.Init(t.Context()); err == nil {
		t.Fatal("account swap accepted")
	}
}
