package modelcheck

import (
	"errors"
	"testing"

	"modelcheck/internal/relayprotocol"
	"modelcheck/internal/relaytransport"
)

func TestRelayGroupErrorReportsProxyFailure(t *testing.T) {
	for _, err := range []error{relaytransport.ErrProxyUnavailable, relaytransport.ErrProxyAddress, relaytransport.ErrProxyNotConfigured} {
		message, _ := relayGroupError(err)
		if message != "上游代理连接失败，请检查站点绑定的代理端点和代理服务状态。" {
			t.Errorf("relayGroupError(%v) = %q", err, message)
		}
	}
}

func TestRelayKeyChoicesScopeToExactGroupAndDedicatedName(t *testing.T) {
	keys := []relayprotocol.Key{
		{ID: "wrong-group", Name: "model-check-k7p4x9", GroupID: "other", Usable: true},
		{ID: "wrong-name", Name: "daily-use", GroupID: "target", Usable: true},
		{ID: "obsolete", Name: "model-check", GroupID: "target", Usable: true},
		{ID: "no-suffix", Name: "model-check-", GroupID: "target", Usable: true},
		{ID: "bad-suffix", Name: "model-check-?1", GroupID: "target", Usable: true},
		{ID: "inactive", Name: "model-check-expired", GroupID: "target", UnavailableReason: "Key 已过期。"},
		{ID: "previous", Name: "model-check-previous", GroupID: "target", Usable: true},
		{ID: "another", Name: "model-check-k7p4x9", GroupID: "target", Usable: true},
	}
	matching := relayMatchingKeys(keys, "target")
	if len(matching) != 3 {
		t.Fatalf("expected only matching group and prefix, got %+v", matching)
	}
	if _, err := chooseRelayKey(matching, "", ""); err == nil {
		t.Fatal("multiple usable keys require an explicit choice")
	}
	if key, err := chooseRelayKey(matching, "", "previous"); err != nil || key.ID != "previous" {
		t.Fatalf("previous key was not reused: %+v, %v", key, err)
	}
	if key, err := chooseRelayKey(matching, "another", "previous"); err != nil || key.ID != "another" {
		t.Fatalf("explicit choice was not applied: %+v, %v", key, err)
	}
	if key, err := chooseRelayKey(matching[:1], "", ""); err == nil || key.ID != "" || err.Error() != "Key 已过期。" {
		t.Fatalf("an unusable matching key must block creation: %+v, %v", key, err)
	}
}

func TestResolveRelayGroupsPreservesIdentityAndRequiresExplicitNameMatch(t *testing.T) {
	remote := relayprotocol.Group{ID: "remote", Name: "新名称", Multiplier: 1.2}
	snapshot := relayGroupSnapshot{
		groups: map[string]relayprotocol.Group{remote.ID: remote},
		bindings: map[string]relayBinding{
			remote.ID: {RemoteID: remote.ID, LocalGroupID: 1, Name: "旧名称", Model: "old-model"},
		},
		local: []groupView{{ID: 1, Name: "旧名称", Model: "old-model"}},
	}
	selection := relaySelection{GroupID: remote.ID, Model: "ignored-without-confirmation"}
	stable, err := snapshot.resolveSelection(selection, remote, true)
	if err != nil || stable.LocalGroupID != 1 || stable.Name != remote.Name || stable.Model != "old-model" {
		t.Fatalf("stable id did not preserve identity and current model on rename: %+v, %v", stable, err)
	}
	if _, err := snapshot.resolveSelection(selection, remote, false); !errors.Is(err, relayMatchRequired) {
		t.Fatalf("name-only match must be explicit: %v", err)
	}
	selection.Name = "另存为新分组"
	separate, err := snapshot.resolveSelection(selection, remote, false)
	if err != nil || !separate.CreateSeparate || separate.LocalGroupID != 0 || separate.Name != selection.Name {
		t.Fatalf("explicit name did not resolve to a new group: %+v, %v", separate, err)
	}
	selection.Name = ""
	selection.LocalGroupID = 1
	selection.ExpectedModel = "old-model"
	confirmed, err := snapshot.resolveSelection(selection, remote, false)
	if err != nil || !confirmed.ConfirmMatch || confirmed.LocalGroupID != 1 || confirmed.Model != selection.Model {
		t.Fatalf("explicit name-only match did not allow confirmed update: %+v, %v", confirmed, err)
	}
}

func TestResolveRelayGroupsWithDuplicateRemoteNames(t *testing.T) {
	first := relayprotocol.Group{ID: "1", Name: "重名", Multiplier: 1}
	second := relayprotocol.Group{ID: "2", Name: "重名", Multiplier: 1}
	snapshot := relayGroupSnapshot{groups: map[string]relayprotocol.Group{first.ID: first, second.ID: second}}
	selection := relaySelection{GroupID: first.ID, Model: "model"}
	if _, err := snapshot.resolveSelection(selection, first, true); !errors.Is(err, relayMatchRequired) {
		t.Fatalf("duplicate remote display names require a local name: %v", err)
	}
	selection.Name = "可区分的本地名称"
	resolved, err := snapshot.resolveSelection(selection, first, true)
	if err != nil || resolved.Name != selection.Name {
		t.Fatalf("explicit name did not resolve the collision: %+v, %v", resolved, err)
	}
	snapshot.local = []groupView{{ID: 12, Name: selection.Name, Model: "model"}}
	snapshot.bindings = map[string]relayBinding{first.ID: {LocalGroupID: 12}}
	selection.Name = ""
	bound, err := snapshot.resolveSelection(selection, first, true)
	if err != nil || bound.Name != resolved.Name {
		t.Fatalf("refresh should preserve an unambiguous local name: %+v, %v", bound, err)
	}
}
