package specdemo

//go:generate homun gen

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/spec"
	"github.com/ironpark/homun/stateful"
)

func genCouponCode() homun.Gen[string] {
	return gen.StringRegex(`^SAVE-[0-9]{2}$`)
}

// Programmatic test-side specs (zero tags or //go:generate in domain.go).

func _(li *LineItem) {
	spec.Struct(li)
	spec.Len(&li.SKU, 3, 12)
	spec.Range(&li.Quantity, 1, 99)
	spec.Range(&li.PriceKRW, 100, 1_000_000)
}

func _(o *Order) {
	spec.Struct(o)
	spec.Len(&o.ID, 4, 16)
	spec.Regex(&o.Email, `^[a-z]{3,10}@[a-z]{3,8}\.(com|io)$`)
	spec.OneOf(&o.Tier, "FREE", "PRO", "ENTERPRISE")
	spec.Custom(&o.CouponCode, genCouponCode)
	spec.Len(&o.Items, 1, 5)
	spec.Range(&o.Timeout, time.Second, 30*time.Second)
	spec.TimeRange(&o.CreatedAt, "2025-01-01", "2025-12-31")
	spec.Ignore(&o.Attachment)
	spec.Ignore(&o.internalID)
}

func _[T any](p *Page[T]) {
	spec.Struct(p)
	spec.Len(&p.Items, 0, 5)
	spec.Range(&p.Total, 0, 100)
}

func _(s SessionStore) {
	spec.Stateful(s)
	spec.Skip(s.Close)
	sessions := spec.Bundle("Sessions")
	sessions.Bind(s.Get, "id")
	sessions.Bind(s.Touch, "id")
	sessions.BindMixed(s.Revoke, "id")
}

func TestSpecOrderAndPage(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		o := t.Draw("order", DefaultOrderGens().Gen())
		if len(o.ID) < 4 || len(o.ID) > 16 {
			t.Fatalf("unexpected ID: %q", o.ID)
		}
		if !strings.Contains(o.Email, "@") {
			t.Fatalf("unexpected Email: %q", o.Email)
		}
		if !slices.Contains([]Tier{"FREE", "PRO", "ENTERPRISE"}, o.Tier) {
			t.Fatalf("unexpected Tier: %q", o.Tier)
		}
		if !strings.HasPrefix(o.CouponCode, "SAVE-") {
			t.Fatalf("unexpected CouponCode: %q", o.CouponCode)
		}
		if o.Attachment != nil || o.internalID != 0 {
			t.Fatalf("ignored fields must remain zero")
		}

		page := t.Draw("page", DefaultPageGens(gen.IntRange(0, 10)).Gen())
		if len(page.Items) > 5 || page.Total < 0 || page.Total > 100 {
			t.Fatalf("unexpected Page: %+v", page)
		}
	}, homun.WithChecks(50))
}

type sessionModel struct {
	live     map[SessionID]string
	sessions stateful.Bundle[SessionID]
}

type sessionSpec struct{}

func (sessionSpec) InitSUT() SessionStore { return NewMemSessionStore() }
func (sessionSpec) InitModel() sessionModel {
	return sessionModel{live: make(map[SessionID]string)}
}
func (sessionSpec) BundleSessions(m sessionModel) stateful.Bundle[SessionID] { return m.sessions }

func (sessionSpec) ModelCreate(m *sessionModel, args SessionStoreCreateArgs, id SessionID, err error) error {
	if err != nil {
		return fmt.Errorf("Create failed: %w", err)
	}
	m.live[id] = args.User
	m.sessions.Add(id)
	return nil
}

func (sessionSpec) ModelGet(m *sessionModel, args SessionStoreGetArgs, user string, ok bool, err error) error {
	if err != nil {
		return err
	}
	want, wantOK := m.live[args.Id]
	if ok != wantOK || user != want {
		return fmt.Errorf("Get(%q): got (%q, %v), want (%q, %v)", args.Id, user, ok, want, wantOK)
	}
	return nil
}

func (sessionSpec) ModelTouch(m *sessionModel, args SessionStoreTouchArgs, err error) error {
	_, exists := m.live[args.Id]
	if exists && err != nil {
		return fmt.Errorf("Touch(%q) failed on live session: %w", args.Id, err)
	}
	if !exists && err == nil {
		return fmt.Errorf("Touch(%q) succeeded on missing session", args.Id)
	}
	return nil
}

func (sessionSpec) ModelRevoke(m *sessionModel, args SessionStoreRevokeArgs, err error) error {
	_, exists := m.live[args.Id]
	if exists {
		if err != nil {
			return fmt.Errorf("Revoke(%q) failed on live session: %w", args.Id, err)
		}
		delete(m.live, args.Id)
		m.sessions.Remove(args.Id)
		return nil
	}
	if err == nil {
		return fmt.Errorf("Revoke(%q) succeeded on missing session", args.Id)
	}
	return nil
}

func TestSpecSessionStoreStateful(t *testing.T) {
	suite := NewSessionStoreSuite(sessionSpec{}).MaxSteps(25)
	stateful.Run(t, suite.Config(), homun.WithChecks(40))
}
