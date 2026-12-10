package bitcointx

import (
	"fmt"
	"time"

	"github.com/Ethernal-Tech/cardano-infrastructure/secrets"
)

// SecretExists reports whether the secret is stored. A read error other than "not found" is
// returned, so the caller never mistakes a failed read for an absent key.
func SecretExists(mngr secrets.SecretsManager, name string) (bool, error) {
	data, exists, err := readSecret(mngr, name)
	clear(data)

	return exists, err
}

// BackupSecret copies the stored secret to "<name>_rotated_<unix seconds UTC>" before it is
// replaced and returns the backup name. A secret that does not exist needs no backup (empty
// name). An existing backup is never overwritten.
func BackupSecret(mngr secrets.SecretsManager, name string, now time.Time) (string, error) {
	data, exists, err := readSecret(mngr, name)
	if err != nil {
		return "", err
	}

	defer clear(data)

	if !exists {
		return "", nil
	}

	backup := fmt.Sprintf("%s_rotated_%d", name, now.UTC().Unix())

	if taken, err := SecretExists(mngr, backup); err != nil {
		return "", err
	} else if taken {
		return "", fmt.Errorf("backup %s already exists", backup)
	}

	if err := mngr.SetSecret(backup, data); err != nil {
		return "", fmt.Errorf("back up secret %s: %w", name, err)
	}

	return backup, nil
}
