package claude

import "testing"

func TestEnsureDeviceIDPoolKeepsSameAccountCredentialsDistinct(t *testing.T) {
	const accountUUID = "11111111-2222-4333-8444-555555555555"
	first := map[string]any{"account_uuid": accountUUID}
	second := map[string]any{"account_uuid": accountUUID}

	firstIDs, _, errFirst := EnsureDeviceIDPool(first)
	if errFirst != nil {
		t.Fatal(errFirst)
	}
	secondIDs, _, errSecond := EnsureDeviceIDPool(second)
	if errSecond != nil {
		t.Fatal(errSecond)
	}
	if len(firstIDs) != 1 || len(secondIDs) != 1 {
		t.Fatalf("device IDs per credential = %d and %d, want 1 each", len(firstIDs), len(secondIDs))
	}
	if firstIDs[0] == secondIDs[0] {
		t.Fatal("credentials of the same account share a device ID")
	}

	again, changed, errAgain := EnsureDeviceIDPool(first)
	if errAgain != nil {
		t.Fatal(errAgain)
	}
	if changed || again[0] != firstIDs[0] {
		t.Fatalf("stored device ID was not kept: changed=%v", changed)
	}
}
