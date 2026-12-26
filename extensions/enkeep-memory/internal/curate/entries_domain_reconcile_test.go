package curate

import (
	"strings"
	"testing"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/people"
)

// TestDomainReconciliation_NeverDowngradesLifeOrHealth catches M8:
// mergeSighting, reconcileMemberCategories, File, Merge, and cardDerive MUST preserve
// the strictest domain (health > life > work) and never silently downgrade to work.
func TestDomainReconciliation_NeverDowngradesLifeOrHealth(t *testing.T) {
	// 1. mergeSighting: work sighting into health or life entry must NOT downgrade.
	healthEntry := &entry.Entry{ID: "h-1", Facet: entry.World, Status: entry.Stable, Domain: entry.Health, Text: "Synthetic recovery plan"}
	workSighting := &entry.Entry{ID: "w-1", Facet: entry.World, Status: entry.Candidate, Domain: entry.Work, Text: "Synthetic recovery plan update"}
	mergeSighting(healthEntry, workSighting, "2026-12-20", nil)
	if healthEntry.Domain != entry.Health {
		t.Fatalf("M8 mergeSighting downgraded health to %q", healthEntry.Domain)
	}

	lifeEntry := &entry.Entry{ID: "l-1", Facet: entry.World, Status: entry.Stable, Domain: entry.Life, Text: "Synthetic family trip"}
	mergeSighting(lifeEntry, workSighting, "2026-12-20", nil)
	if lifeEntry.Domain != entry.Life {
		t.Fatalf("M8 mergeSighting downgraded life to %q", lifeEntry.Domain)
	}

	// 2. File + reconcileMemberCategories: filing a health member into a work class upgrades class to health.
	c, _ := newCurator(t, nil, "shadow")
	s := c.St.S
	s.Entries["cls-work"] = &entry.Entry{ID: "cls-work", Facet: entry.World, Grain: entry.Class, Status: entry.Stable, Domain: entry.Work, Text: "Synthetic class"}
	s.Entries["act-health"] = &entry.Entry{ID: "act-health", Facet: entry.World, Grain: entry.Action, Status: entry.Stable, Domain: entry.Health, Text: "Synthetic health action"}
	if err := c.File("act-health", "cls-work", "r1"); err != nil {
		t.Fatalf("File: %v", err)
	}
	if s.Entries["cls-work"].Domain != entry.Health {
		t.Fatalf("M8 File/reconcileMemberCategories failed to preserve health domain: got %q", s.Entries["cls-work"].Domain)
	}

	// 3. Merge: merging a health entry into a work entry must upgrade into.Domain to health (never downgrade).
	s.Entries["into-work"] = &entry.Entry{ID: "into-work", Facet: entry.World, Grain: entry.Action, Status: entry.Stable, Domain: entry.Work, Text: "Synthetic target"}
	s.Entries["from-health"] = &entry.Entry{ID: "from-health", Facet: entry.World, Grain: entry.Action, Status: entry.Stable, Domain: entry.Health, Text: "Synthetic health source"}
	if err := c.Merge("from-health", "into-work", "dup", "r2"); err != nil {
		t.Fatalf("Merge: %v", err)
	}
	if s.Entries["into-work"].Domain != entry.Health {
		t.Fatalf("M8 Merge downgraded/dropped health domain: got %q", s.Entries["into-work"].Domain)
	}

	// 4. cardDerive: member health/life domain must not be overwritten to work.
	s.Entries["m-work"] = &entry.Entry{ID: "m-work", Facet: entry.People, Status: entry.Stable, Domain: entry.Work, Text: "Synthetic work fact"}
	s.Entries["m-life"] = &entry.Entry{ID: "m-life", Facet: entry.People, Status: entry.Stable, Domain: entry.Life, Text: "Synthetic life fact"}
	derived := &entry.Entry{ID: "card-line", Facet: entry.People, Members: []string{"m-work", "m-life"}}
	c.cardDerive(derived)
	if derived.Domain != entry.Life {
		t.Fatalf("M8 cardDerive downgraded life member to %q", derived.Domain)
	}
}

// TestKBPersonCardWriteback_ExcludesLifeAndHealth proves B4:
// KB person pages are shared across all scenes, so cardProfile MUST exclude all life,
// health, and pre-relabel health-text entries (even when K22 switches are enabled).
func TestKBPersonCardWriteback_ExcludesLifeAndHealth(t *testing.T) {
	ev := []entry.Evidence{{Source: entry.SrcChat, Ref: "chats/g1/messages/2026-12-20.md", Day: "2026-12-20", Who: entry.WhoSelf, Quote: "direct note"}}
	for _, relabelVer := range []int{1, 0} {
		c, _ := newCurator(t, nil, "shadow")
		s := c.St.S
		s.DomainRelabelVersion = relabelVer
		s.Switches["K22"] = entry.SwitchSetting{Value: "on", By: "user"}
		s.Switches["K22.health"] = entry.SwitchSetting{Value: "on", By: "user"}
		s.Switches["K22.relationships"] = entry.SwitchSetting{Value: "on", By: "user"}

		healthDom := entry.Health
		healthText := "Synthetic clinic follow-up tokenkbhealth"
		if relabelVer == 0 {
			healthDom = entry.Work
			healthText = "Synthetic blood pressure clinic visit tokenkbhealth"
		}
		s.Entries["p-work"] = &entry.Entry{ID: "p-work", Facet: entry.People, Person: "person:alice", Status: entry.Stable, Domain: entry.Work, Text: "Leads platform rollout tokenkbwork", Evidence: ev, Last: "2026-12-20"}
		s.Entries["p-life"] = &entry.Entry{ID: "p-life", Facet: entry.People, Person: "person:alice", Status: entry.Stable, Domain: entry.Life, Text: "Attends family dinner tokenkblife", Evidence: ev, Last: "2026-12-20"}
		s.Entries["p-health"] = &entry.Entry{ID: "p-health", Facet: entry.People, Person: "person:alice", Status: entry.Stable, Domain: healthDom, Text: healthText, Evidence: ev, Last: "2026-12-20"}

		card := &people.Card{
			Persons: []string{"person:alice"},
			Parts: map[string][]people.Line{
				people.SecFacts: {
					{ID: "p-work", Text: s.Entries["p-work"].Text, Evidence: 1},
					{ID: "p-life", Text: s.Entries["p-life"].Text, Evidence: 1},
					{ID: "p-health", Text: s.Entries["p-health"].Text, Evidence: 1},
				},
			},
		}
		prof, _ := c.cardProfile(card, true)
		if len(prof.Facts) != 1 || !strings.Contains(prof.Facts[0].Text, "tokenkbwork") {
			t.Fatalf("relabelVer=%d KB cardProfile leaked or dropped facts: %+v", relabelVer, prof.Facts)
		}
	}
}
