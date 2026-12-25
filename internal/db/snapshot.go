package db

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/typedock/typedock/internal/core"
)

// SnapshotSQLite creates a consistent, self-contained SQLite backup file at dstPath
// using VACUUM INTO (capturing WAL state), restricts permissions to 0600, and verifies
// the resulting database can be opened and queried.
func SnapshotSQLite(srcDB *DB, dstPath string) error {
	if srcDB == nil || srcDB.Driver != "sqlite" {
		return errors.New("snapshot requires an open sqlite database")
	}
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o700); err != nil {
		return fmt.Errorf("create snapshot dir: %w", err)
	}
	if err := os.Remove(dstPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove existing snapshot target: %w", err)
	}
	escaped := strings.ReplaceAll(dstPath, "'", "''")
	if _, err := srcDB.Exec(fmt.Sprintf("VACUUM INTO '%s'", escaped)); err != nil {
		return errors.Join(fmt.Errorf("vacuum into snapshot: %w", err), removeIfExists(dstPath))
	}
	if err := os.Chmod(dstPath, 0o600); err != nil {
		return errors.Join(fmt.Errorf("chmod snapshot: %w", err), removeIfExists(dstPath))
	}
	verifyCfg := &core.Config{
		DBDriver:     "sqlite",
		DBSQLitePath: dstPath,
	}
	verifyDB, err := Open(verifyCfg)
	if err != nil {
		return errors.Join(fmt.Errorf("verify snapshot open: %w", err), removeIfExists(dstPath))
	}
	var one int
	qErr := verifyDB.QueryRow(`SELECT 1`).Scan(&one)
	cErr := verifyDB.Close()
	if err := errors.Join(qErr, cErr); err != nil {
		return errors.Join(fmt.Errorf("verify snapshot query: %w", err), removeIfExists(dstPath))
	}
	return nil
}

func removeIfExists(path string) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// SnapshotSQLitePath opens the SQLite database at srcPath and writes a consistent
// 0600 snapshot to dstPath via VACUUM INTO.
func SnapshotSQLitePath(srcPath, dstPath string) (err error) {
	srcCfg := &core.Config{
		DBDriver:     "sqlite",
		DBSQLitePath: srcPath,
	}
	srcDB, err := Open(srcCfg)
	if err != nil {
		return fmt.Errorf("open source sqlite db: %w", err)
	}
	defer func() {
		err = errors.Join(err, srcDB.Close())
	}()
	return SnapshotSQLite(srcDB, dstPath)
}
