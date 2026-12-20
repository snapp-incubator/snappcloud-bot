package report

import (
	"slices"
	"testing"
)

func TestRoutingValidate(t *testing.T) {
	for _, rt := range []Routing{
		{Groups: []RecipientGroup{{Teams: []string{"a"}}, {Teams: []string{"b", "a"}}}},
		{Groups: []RecipientGroup{{}}},
		{Groups: []RecipientGroup{{AdditionalReceivers: []string{"a@example.com"}}}},
		{Groups: []RecipientGroup{{Teams: []string{"a"}, AdditionalReceivers: []string{"not an address"}}}},
		{Others: []string{"not an address"}},
		{Cc: []string{"x@snapp.cab\r\nBcc: y@evil.com"}},
	} {
		if rt.Validate() == nil {
			t.Errorf("%+v accepted", rt)
		}
	}
	if err := (Routing{
		Groups: []RecipientGroup{
			{Teams: []string{"a", "b"}, AdditionalReceivers: []string{"lead@example.com"}},
			{Teams: []string{"c"}},
		},
		Cc: []string{"cto@snapp.cab"},
	}).Validate(); err != nil {
		t.Error(err)
	}
}

func TestRouteByTeamAdditionalReceivers(t *testing.T) {
	rt := Routing{
		Groups: []RecipientGroup{
			{Teams: []string{"team-a", "team-b"}, AdditionalReceivers: []string{"B@example.com", "extra@example.com"}},
			{Teams: []string{"team-c"}, AdditionalReceivers: []string{"lead@example.com"}},
			{Teams: []string{"quiet"}, AdditionalReceivers: []string{"quiet@example.com"}},
		},
		Others: []string{"others@example.com"},
		Cc:     []string{"cc@example.com"},
	}
	byTeam := map[string][]string{
		"team-a": {"item1"},
		"team-b": {"item2"},
		"team-c": {"item3"},
		"team-d": {"item4"},
	}
	admins := map[string][]string{
		"team-a": {"a@example.com", "b@example.com"},
		"team-b": {"b@example.com", "c@example.com"},
		"team-d": {"d@example.com"},
	}

	got := RouteByTeam(rt, byTeam, admins)
	if len(got) != 3 {
		t.Fatalf("groups = %+v", got)
	}
	if !slices.Equal(got[0].To, []string{"a@example.com", "b@example.com", "c@example.com", "extra@example.com"}) {
		t.Errorf("team-a/team-b To = %v", got[0].To)
	}
	if !slices.Equal(got[1].To, []string{"lead@example.com"}) || !slices.Equal(got[1].NoAdmins, []string{"team-c"}) {
		t.Errorf("team-c = %+v", got[1])
	}
	if got[2].Name != OthersName || !slices.Equal(got[2].To, rt.Others) || !slices.Equal(got[2].Cc, rt.Cc) {
		t.Errorf("others = %+v", got[2])
	}
}
