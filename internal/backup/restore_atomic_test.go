package backup

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/typedock/typedock/internal/content"
)

func TestRestoreRollbackPreservesExistingDataOnMidwayFailure(t *testing.T) {
	ctx := context.Background()
	srcCfg, srcDB := setupTestInstance(t, "https://src.example.com")
	dstCfg, dstDB := setupTestInstance(t, "https://dst.example.com")

	// Seed destination DB with 3 posts that must survive a failed --force restore.
	dstPosts := content.NewPostService(dstDB)
	for i, title := range []string{"Keep 1", "Keep 2", "Keep 3"} {
		if _, err := dstPosts.Create(content.PostInput{
			Title:  title,
			Slug:   "keep-" + string(rune('1'+i)),
			Status: "published",
		}); err != nil {
			t.Fatalf("seed dst post %d: %v", i, err)
		}
	}

	// Create a valid backup from srcDB, then corrupt db/posts.jsonl and recompute manifest SHA256
	// so verification passes and failure happens mid-restore after clearSelectedTables.
	created, err := Create(ctx, srcCfg, srcDB, CreateOptions{})
	if err != nil {
		t.Fatalf("Create backup: %v", err)
	}
	corruptZipPath := filepath.Join(t.TempDir(), "corrupt-posts.zip")
	if err := rewriteZipWithCorruptPosts(created.Path, corruptZipPath); err != nil {
		t.Fatalf("rewriteZipWithCorruptPosts: %v", err)
	}

	if _, err := Restore(ctx, dstCfg, dstDB, corruptZipPath, RestoreOptions{
		Components: []Component{ComponentContent},
		Force:      true,
	}); err == nil {
		t.Fatalf("expected Restore to fail on corrupt posts.jsonl")
	}

	var count int
	if err := dstDB.QueryRow(`SELECT COUNT(*) FROM posts`).Scan(&count); err != nil {
		t.Fatalf("count posts after failed restore: %v", err)
	}
	if count != 3 {
		t.Fatalf("existing posts were lost after failed restore: got %d, want 3", count)
	}
}

func rewriteZipWithCorruptPosts(srcZip, dstZip string) error {
	zr, err := zip.OpenReader(srcZip)
	if err != nil {
		return err
	}
	defer func() {
		err = zr.Close()
	}()

	outFile, err := os.Create(dstZip)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := outFile.Close(); err == nil {
			err = cerr
		}
	}()

	zw := zip.NewWriter(outFile)
	var manifest Manifest
	fileContents := map[string][]byte{}
	var order []string
	for _, f := range zr.File {
		rc, oErr := f.Open()
		if oErr != nil {
			return oErr
		}
		var buf []byte
		buf, oErr = readAllBytes(rc)
		if cErr := rc.Close(); oErr == nil {
			oErr = cErr
		}
		if oErr != nil {
			return oErr
		}
		if f.Name == ManifestFilename {
			if uErr := json.Unmarshal(buf, &manifest); uErr != nil {
				return uErr
			}
			continue
		}
		if f.Name == "db/posts.jsonl" {
			buf = []byte("{\"columns\":[\"id\",\"title\"]}\nnot-valid-json-row\n")
			sum := sha256.Sum256(buf)
			for i := range manifest.Files {
				if manifest.Files[i].Path == f.Name {
					manifest.Files[i].SHA256 = hex.EncodeToString(sum[:])
					manifest.Files[i].Size = int64(len(buf))
				}
			}
		}
		fileContents[f.Name] = buf
		order = append(order, f.Name)
	}
	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	if w, wErr := zw.Create(ManifestFilename); wErr != nil {
		return wErr
	} else if _, wErr := w.Write(manifestBytes); wErr != nil {
		return wErr
	}
	for _, name := range order {
		w, wErr := zw.Create(name)
		if wErr != nil {
			return wErr
		}
		if _, wErr := w.Write(fileContents[name]); wErr != nil {
			return wErr
		}
	}
	return zw.Close()
}

func readAllBytes(r interface{ Read([]byte) (int, error) }) ([]byte, error) {
	var out []byte
	buf := make([]byte, 4096)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			out = append(out, buf[:n]...)
		}
		if err != nil {
			if err.Error() == "EOF" {
				return out, nil
			}
			return nil, err
		}
	}
}
