// SPDX-License-Identifier: AGPL-3.0-only

package vault

import (
	"bytes"
	"testing"

	"github.com/google/uuid"
)

func TestValueAADLayout(t *testing.T) {
	got := valueAAD(testTenant, uuid.Nil, PurposeIdempotency, []byte("k\x00h"))
	var want []byte
	want = append(want, "ohs.vault.value.v1"...)
	want = append(want, testTenant[:]...)
	want = append(want, make([]byte, 16)...)
	want = append(want, "idempotency_response"...)
	want = append(want, 0x00, 'k', 0x00, 'h')
	if !bytes.Equal(got, want) {
		t.Fatalf("aad\n got %x\nwant %x", got, want)
	}
	// A value can never pass for a row: the labels differ.
	if bytes.Equal(valueAAD(testTenant, testUser, "samples", nil), rowAAD(testTenant, testUser, "samples", nil)) {
		t.Fatal("value and row AAD collide")
	}
}

func TestIsSealedValue(t *testing.T) {
	keys, err := GenerateUserKeys(1)
	if err != nil {
		t.Fatal(err)
	}
	uv := UserVaultOf(testTenant, testUser, keys)
	sealed, err := uv.SealValue(PurposeShareLabel, []byte("id"), []byte("for Dr X"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		in   []byte
		want bool
	}{
		{"sealed", sealed, true},
		{"sealed empty plaintext", must(uv.SealValue(PurposeShareLabel, []byte("id"), nil)), true},
		{"nil", nil, false},
		{"empty body", []byte{}, false},
		{"json object", []byte(`{"id":"x"}`), false},
		{"json array", []byte(`[1,2]`), false},
		{"label", []byte("for Dr X, cardio"), false},
		{"format byte, too short", []byte{0x02, 0, 0, 0, 1}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsSealedValue(tc.in); got != tc.want {
				t.Fatalf("IsSealedValue = %v, want %v", got, tc.want)
			}
		})
	}
}

func must(b []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return b
}

func TestUserValueRoundTripAndBinding(t *testing.T) {
	k1, err := GenerateUserKeys(1)
	if err != nil {
		t.Fatal(err)
	}
	k2, err := GenerateUserKeys(2)
	if err != nil {
		t.Fatal(err)
	}
	uv := UserVaultOf(testTenant, testUser, k1)
	sealed, err := uv.SealValue(PurposeShareLabel, []byte("share-1"), []byte("for Dr X"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := uv.OpenValue(PurposeShareLabel, []byte("share-1"), sealed)
	if err != nil || string(got) != "for Dr X" {
		t.Fatalf("open: %q, %v", got, err)
	}
	// After a user key rotation the old value still opens.
	rotated := UserVaultOf(testTenant, testUser, k1, k2)
	if got, err := rotated.OpenValue(PurposeShareLabel, []byte("share-1"), sealed); err != nil || string(got) != "for Dr X" {
		t.Fatalf("open after rotation: %q, %v", got, err)
	}
	other := uuid.MustParse("33333333-3333-4333-8333-333333333333")
	flipped := bytes.Clone(sealed)
	flipped[len(flipped)-1] ^= 1
	for _, tc := range []struct {
		name     string
		uv       *UserVault
		purpose  string
		identity string
		sealed   []byte
	}{
		{"another identity", uv, PurposeShareLabel, "share-2", sealed},
		{"another purpose", uv, PurposeIdempotency, "share-1", sealed},
		{"another user", UserVaultOf(testTenant, other, k1), PurposeShareLabel, "share-1", sealed},
		{"another tenant", UserVaultOf(other, testUser, k1), PurposeShareLabel, "share-1", sealed},
		{"a flipped bit", uv, PurposeShareLabel, "share-1", flipped},
		{"clear bytes", uv, PurposeShareLabel, "share-1", []byte("for Dr X")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := tc.uv.OpenValue(tc.purpose, []byte(tc.identity), tc.sealed); err != ErrOpen {
				t.Fatalf("err = %v, want ErrOpen", err)
			}
		})
	}
}

func TestShareLabelSealOpen(t *testing.T) {
	keys, err := GenerateUserKeys(1)
	if err != nil {
		t.Fatal(err)
	}
	uv := UserVaultOf(testTenant, testUser, keys)
	id, other := uuid.New(), uuid.New()
	sealed, err := uv.SealLabel(id, "for Dr X, cardio")
	if err != nil {
		t.Fatal(err)
	}
	if !IsSealedLabel(sealed) || bytes.Contains([]byte(sealed), []byte("Dr X")) {
		t.Fatalf("stored label %q is not sealed", sealed)
	}
	if empty, err := uv.SealLabel(id, ""); err != nil || empty != "" {
		t.Fatalf("an empty label is stored %q, %v; want it empty", empty, err)
	}
	for _, tc := range []struct {
		name   string
		id     uuid.UUID
		stored string
		want   string
		fails  bool
	}{
		{"its share", id, sealed, "for Dr X, cardio", false},
		{"another share", other, sealed, "", true},
		{"clear label", id, "for Dr X", "", true},
		{"prefix without a value", id, SealedLabelPrefix, "", true},
		{"not base64", id, SealedLabelPrefix + "***", "", true},
		{"cut short", id, sealed[:len(sealed)-4], "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := uv.OpenLabel(tc.id, tc.stored)
			if tc.fails {
				if err != ErrOpen {
					t.Fatalf("OpenLabel = %q, %v; want ErrOpen", got, err)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("OpenLabel = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}
