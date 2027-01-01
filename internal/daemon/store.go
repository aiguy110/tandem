package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/aiguy110/tandem/internal/assets"
	"github.com/aiguy110/tandem/internal/store"
)

// openStore opens the database.
func (d *server) openStore(ctx context.Context) error {
	var err error
	_, statErr := os.Stat(d.cfg.DBPath)
	d.freshInstall = errors.Is(statErr, os.ErrNotExist)
	if err := protectDatabase(d.cfg.DBPath); err != nil {
		return fmt.Errorf("protect Tandem database: %w", err)
	}
	d.db, err = store.Open(d.cfg.DBPath)
	if err != nil {
		return err
	}
	d.onStop(func() { d.db.Close() })
	return nil
}

// The database now holds Telegram credentials. SQLite derives permissions of
// new journal files from the database; tighten existing sidecars too.
func protectDatabase(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	err = f.Chmod(0o600)
	closeErr := f.Close()
	if err := errors.Join(err, closeErr); err != nil {
		return err
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if err := os.Chmod(path+suffix, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// openAssets opens the store of prompt and tool images.
func (d *server) openAssets(ctx context.Context) error {
	var err error
	d.assetStore, err = assets.Open(d.cfg.AssetsDir, d.db)
	if err != nil {
		return err
	}
	d.clientOptions.Asset, d.clientOptions.PutAsset = d.assetStore.Get, d.assetStore.Put
	return nil
}
