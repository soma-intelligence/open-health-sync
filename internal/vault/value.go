// SPDX-License-Identifier: AGPL-3.0-only

package vault

import (
	"context"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Values sealed outside ohs_data: a stored API response, a share's label.
// They use the row format (0x02 || key version || nonce || ciphertext || tag)
// with an AAD of their own, so a sealed value can never pass for a sealed row
// or for another value:
//
//	"ohs.vault.value.v1" || tenant_id (16) || user_id (16, zero for a tenant value) || purpose || 0x00 || identity
//
// A user value is sealed under the user's data key. A tenant value is sealed
// under a key derived from the tenant key with HKDF-SHA-256 (info
// "ohs.vault.tenant.value.v1"), never under the tenant key itself, which
// only wraps user keys.

const (
	valueAADLabel  = "ohs.vault.value.v1"
	tenantValueKDF = "ohs.vault.tenant.value.v1"
)

// The purposes of the sealed values. A purpose ends the AAD before the
// identity: a value sealed for one purpose does not open for another.
const (
	// PurposeIdempotency is a response stored for an Idempotency-Key
	// replay (tenant value; identity: key 0x00 request hash).
	PurposeIdempotency = "idempotency_response"
	// PurposeShareLabel is the label of a share link (user value;
	// identity: the share id).
	PurposeShareLabel = "share_label"
)

// IdempotencyIdentity is the identity a stored Idempotency-Key response is
// sealed with: the key, 0x00, the hash of the request.
func IdempotencyIdentity(key, requestHash string) []byte {
	return append(append([]byte(key), 0x00), requestHash...)
}

func valueAAD(tenant, user uuid.UUID, purpose string, identity []byte) []byte {
	b := make([]byte, 0, len(valueAADLabel)+16+16+len(purpose)+1+len(identity))
	b = append(b, valueAADLabel...)
	b = append(b, tenant[:]...)
	b = append(b, user[:]...)
	b = append(b, purpose...)
	b = append(b, 0x00)
	return append(b, identity...)
}

// IsSealedValue reports whether b has the shape of a sealed value: the
// format byte and room for the nonce and the tag. Stored clear values this
// package replaces (a JSON response, a one line label) never start with the
// format byte, which is a control character.
func IsSealedValue(b []byte) bool { return len(b) >= rowOverhead && b[0] == rowFormat }

// SealValue seals plain for purpose under the user's newest data key, bound
// to identity.
func (u *UserVault) SealValue(purpose string, identity, plain []byte) ([]byte, error) {
	sealed, err := sealRow(&u.newest.Data, u.newest.Version, valueAAD(u.tenant, u.user, purpose, identity), plain)
	u.metrics.seal(err == nil)
	return sealed, err
}

// OpenValue opens what SealValue returned for the same purpose and
// identity. Any failure is ErrOpen.
func (u *UserVault) OpenValue(purpose string, identity, sealed []byte) ([]byte, error) {
	plain, err := openRow(func(version uint32) (*[32]byte, error) {
		k, err := u.Keys(version)
		if err != nil {
			return nil, err
		}
		return &k.Data, nil
	}, valueAAD(u.tenant, u.user, purpose, identity), sealed)
	u.metrics.open(err == nil)
	if err != nil {
		u.metrics.openFailure(failRow)
		return nil, ErrOpen
	}
	return plain, nil
}

// tenantValueKey derives the key of the tenant values from a tenant key.
func tenantValueKey(tk *tenantKey) (*[32]byte, error) {
	k, err := hkdf.Key(sha256.New, tk[:], nil, tenantValueKDF, 32)
	if err != nil {
		return nil, fmt.Errorf("vault: tenant value key: %w", err)
	}
	return (*[32]byte)(k), nil
}

// newestTenantVersion is the newest key version of the tenant, giving the
// tenant a key first when it has none.
func (v *Vault) newestTenantVersion(ctx context.Context, tenant uuid.UUID) (uint32, error) {
	for range 2 {
		var version uint32
		err := v.pool.QueryRow(ctx, `SELECT version FROM ohs_core.vault_keys
			WHERE tenant_id = $1 AND user_id IS NULL ORDER BY version DESC LIMIT 1`, tenant).Scan(&version)
		if err == nil {
			return version, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return 0, fmt.Errorf("vault: tenant key: %w", err)
		}
		tx, err := v.pool.Begin(ctx)
		if err != nil {
			return 0, fmt.Errorf("vault: begin: %w", err)
		}
		err = v.EnsureTenant(ctx, tx, tenant)
		if err == nil {
			err = tx.Commit(ctx)
		}
		_ = tx.Rollback(context.WithoutCancel(ctx))
		if err != nil {
			return 0, err
		}
	}
	return 0, errors.New("vault: the tenant key was created and then vanished")
}

// SealTenantValue seals plain for purpose under the tenant's newest key,
// bound to identity. The tenant is given a key when it has none.
func (v *Vault) SealTenantValue(ctx context.Context, tenant uuid.UUID, purpose string, identity, plain []byte) ([]byte, error) {
	if !v.canOpen {
		return nil, ErrCannotOpen
	}
	version, err := v.newestTenantVersion(ctx, tenant)
	if err != nil {
		return nil, err
	}
	tk, err := v.tenantKey(ctx, v.pool, tenant, version)
	if err != nil {
		return nil, err
	}
	defer tk.Zero()
	key, err := tenantValueKey(tk)
	if err != nil {
		return nil, err
	}
	defer clear(key[:])
	sealed, err := sealRow(key, version, valueAAD(tenant, uuid.Nil, purpose, identity), plain)
	v.metrics.seal(err == nil)
	return sealed, err
}

// OpenTenantValue opens what SealTenantValue returned for the same tenant,
// purpose and identity, whatever tenant key version sealed it. A value that
// does not open is ErrOpen; a key provider that is down is an error
// wrapping ErrProviderUnavailable.
func (v *Vault) OpenTenantValue(ctx context.Context, tenant uuid.UUID, purpose string, identity, sealed []byte) ([]byte, error) {
	if !v.canOpen {
		return nil, ErrCannotOpen
	}
	if !IsSealedValue(sealed) {
		return nil, ErrOpen
	}
	var (
		keyErr error
		key    *[32]byte
	)
	plain, err := openRow(func(version uint32) (*[32]byte, error) {
		tk, err := v.tenantKey(ctx, v.pool, tenant, version)
		if err != nil {
			keyErr = err
			return nil, err
		}
		defer tk.Zero()
		key, err = tenantValueKey(tk)
		return key, err
	}, valueAAD(tenant, uuid.Nil, purpose, identity), sealed)
	if key != nil {
		clear(key[:])
	}
	if keyErr != nil && errors.Is(keyErr, ErrProviderUnavailable) {
		return nil, keyErr
	}
	v.metrics.open(err == nil)
	if err != nil {
		v.metrics.openFailure(failRow)
		return nil, ErrOpen
	}
	return plain, nil
}

// SealedLabelPrefix starts a share label stored sealed: the base64 of the
// value SealValue returned follows it. A clear label is one line of text
// with no control character (shl.CheckLabel), so it never starts with it.
const SealedLabelPrefix = "\x01ohs.vault.v1:"

// IsSealedLabel reports whether a stored share label is sealed. An empty
// label is stored empty: there is nothing to hide.
func IsSealedLabel(stored string) bool { return strings.HasPrefix(stored, SealedLabelPrefix) }

// SealLabel is the label column of the share id: label sealed under the
// user's data key, bound to the id. An empty label stays empty.
func (u *UserVault) SealLabel(id uuid.UUID, label string) (string, error) {
	if label == "" {
		return "", nil
	}
	sealed, err := u.SealValue(PurposeShareLabel, id[:], []byte(label))
	if err != nil {
		return "", fmt.Errorf("vault: seal label: %w", err)
	}
	return SealedLabelPrefix + base64.RawStdEncoding.EncodeToString(sealed), nil
}

// OpenLabel is the label a sealed label column of the share id holds. Any
// failure is ErrOpen.
func (u *UserVault) OpenLabel(id uuid.UUID, stored string) (string, error) {
	raw, err := base64.RawStdEncoding.DecodeString(strings.TrimPrefix(stored, SealedLabelPrefix))
	if err != nil || !IsSealedLabel(stored) {
		return "", ErrOpen
	}
	plain, err := u.OpenValue(PurposeShareLabel, id[:], raw)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}
