// SPDX-License-Identifier: AGPL-3.0-only

package vault

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// CreateSubject gives subject, a user row of the tenant created in tx, the
// keys the data of user moves under when the person is unlinked
// (docs/deletion-unlink.md): version 1, with a new data key and new KEM keys,
// wrapped by the tenant key like any user key. Rows and raw objects are
// opened under the user's keys and sealed again under these before the
// user's keys are shredded.
//
// The index key is the user's: the dedup hashes, source keys and content
// MACs of the moved rows are made with it, and keeping it keeps them valid
// without the record content they were computed from (RotateUser keeps it
// for the same reason). It is no secret about the person once their keys and
// row are gone, but it means a copy of the database from before the
// deletion holds rows with the same keyed hashes as the subject's.
//
// A subject that already has keys (a retried move) is left as it is. A user
// without keys is ErrNoKeys: there is nothing sealed to move.
func (v *Vault) CreateSubject(ctx context.Context, tx pgx.Tx, tenant, user, subject uuid.UUID) error {
	if !v.canOpen {
		return ErrCannotOpen
	}
	var has bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM ohs_core.vault_keys
		WHERE tenant_id = $1 AND user_id = $2)`, tenant, subject).Scan(&has); err != nil {
		return fmt.Errorf("vault: subject keys: %w", err)
	}
	if has {
		return nil
	}
	var (
		current uint32
		wrapped []byte
		parent  string
	)
	err := tx.QueryRow(ctx, `SELECT version, wrapped, parent_version FROM ohs_core.vault_keys
		WHERE tenant_id = $1 AND user_id = $2 ORDER BY version DESC LIMIT 1`, tenant, user).Scan(&current, &wrapped, &parent)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("vault: user %s: %w", user, ErrNoKeys)
	}
	if err != nil {
		return fmt.Errorf("vault: user keys: %w", err)
	}
	old, err := v.openUserKey(ctx, userRef{tenant, user}, current, wrapped, parent)
	if err != nil {
		return err
	}
	defer old.Zero()
	fresh, err := GenerateUserKeys(1)
	if err != nil {
		return err
	}
	defer fresh.Zero()
	fresh.Index = old.Index
	pub, err := fresh.Public()
	if err != nil {
		return err
	}
	tk, tver, err := v.ensureTenantKey(ctx, tx, tenant)
	if err != nil {
		return err
	}
	defer tk.Zero()
	plain := fresh.Marshal()
	defer clear(plain)
	sealed, err := sealRow((*[32]byte)(tk), tver, keyAAD(tenant, subject, 1), plain)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO ohs_core.vault_keys (tenant_id, user_id, version, wrapped, parent_version, kem_public)
		VALUES ($1, $2, 1, $3, $4, $5)`, tenant, subject, sealed, strconv.FormatUint(uint64(tver), 10), pub.Marshal()); err != nil {
		return fmt.Errorf("vault: insert subject key: %w", err)
	}
	return nil
}
