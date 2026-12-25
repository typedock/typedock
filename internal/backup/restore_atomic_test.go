package backup

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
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

	_, err = Restore(ctx, dstCfg, dstDB, corruptZipPath, RestoreOptions{
		Components: []Component{ComponentContent},
		Force:      true,
	})
	if err == nil || !strings.Contains(err.Error(), "restore table posts") {
		t.Fatalf("expected Restore to fail mid-way at restore table posts, got: %v", err)
	}

	var count int
	if err := dstDB.QueryRow(`SELECT COUNT(*) FROM posts`).Scan(&count); err != nil {
		t.Fatalf("count posts after failed restore: %v", err)
	}
	if count != 3 {
		t.Fatalf("existing posts were lost after failed restore: got %d, want 3", count)
	}
}

func TestRestoreRollbackRevertsOverwrittenAndNewFilesOnFailure(t *testing.T) {
	ctx := context.Background()
	srcCfg, srcDB := setupTestInstance(t, "https://src.example.com")
	dstCfg, dstDB := setupTestInstance(t, "https://dst.example.com")

	// Seed destination uploads with an existing file that must not stay overwritten on failure.
	dstHero := filepath.Join(dstCfg.UploadsDir(), "hero.png")
	if err := os.WriteFile(dstHero, []byte("ORIGINAL_HERO"), 0o644); err != nil {
		t.Fatalf("write dst hero: %v", err)
	}

	// Seed source uploads with a conflicting filename and a brand-new filename.
	if err := os.WriteFile(filepath.Join(srcCfg.UploadsDir(), "hero.png"), []byte("BACKUP_HERO"), 0o644); err != nil {
		t.Fatalf("write src hero: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcCfg.UploadsDir(), "new-only.png"), []byte("NEW_ONLY"), 0o644); err != nil {
		t.Fatalf("write src new-only: %v", err)
	}

	created, err := Create(ctx, srcCfg, srcDB, CreateOptions{})
	if err != nil {
		t.Fatalf("Create backup: %v", err)
	}
	corruptZipPath := filepath.Join(t.TempDir(), "corrupt-with-uploads.zip")
	if err := rewriteZipWithCorruptPosts(created.Path, corruptZipPath); err != nil {
		t.Fatalf("rewriteZipWithCorruptPosts: %v", err)
	}

	_, err = Restore(ctx, dstCfg, dstDB, corruptZipPath, RestoreOptions{
		Components: []Component{ComponentContent, ComponentUploads},
		Force:      true,
	})
	if err == nil || !strings.Contains(err.Error(), "restore table posts") {
		t.Fatalf("expected Restore to fail mid-way at restore table posts after extracting uploads, got: %v", err)
	}

	gotHero, err := os.ReadFile(dstHero)
	if err != nil {
		t.Fatalf("read dst hero after rollback: %v", err)
	}
	if string(gotHero) != "ORIGINAL_HERO" {
		t.Fatalf("dst hero was not rolled back: got %q, want ORIGINAL_HERO", string(gotHero))
	}
	if _, err := os.Stat(filepath.Join(dstCfg.UploadsDir(), "new-only.png")); !os.IsNotExist(err) {
		t.Fatalf("newly extracted file should be removed on rollback, stat err=%v", err)
	}
}

func TestRestoreRecomputesLegacyReaderGateMetadata(t *testing.T) {
	ctx := context.Background()
	srcCfg, srcDB := setupTestInstance(t, "https://src.example.com")
	dstCfg, dstDB := setupTestInstance(t, "https://dst.example.com")

	nested := `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"PUBLIC_PART"}]},{"type":"blockquote","content":[{"type":"componentBlock","attrs":{"component":"reader_gate","params":{}}},{"type":"paragraph","content":[{"type":"text","text":"BACKUP_SECRET_TEXT"}]}]}]}`
	srcPosts := content.NewPostService(srcDB)
	seedPost, err := srcPosts.Create(content.PostInput{
		Title:  "Legacy Backup",
		Slug:   "legacy-bak",
		Status: "published",
		Locale: "en",
	})
	if err != nil {
		t.Fatalf("create seed post in srcDB: %v", err)
	}
	if _, err := srcDB.Exec(`
		UPDATE posts SET body = ?, body_markdown = 'BACKUP_SECRET_TEXT', has_reader_gate = 0, public_text = 'PUBLIC_PART BACKUP_SECRET_TEXT' WHERE id = ?
	`, nested, seedPost.ID); err != nil {
		t.Fatalf("simulate legacy post in srcDB: %v", err)
	}

	created, err := Create(ctx, srcCfg, srcDB, CreateOptions{Components: []Component{ComponentContent}})
	if err != nil {
		t.Fatalf("Create backup: %v", err)
	}
	if _, err := Restore(ctx, dstCfg, dstDB, created.Path, RestoreOptions{
		Components: []Component{ComponentContent},
		Force:      true,
	}); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	var hasGate int
	var publicText string
	if err := dstDB.QueryRow(`SELECT has_reader_gate, COALESCE(public_text, '') FROM posts WHERE id = ?`, seedPost.ID).Scan(&hasGate, &publicText); err != nil {
		t.Fatalf("query restored post: %v", err)
	}
	if hasGate != 1 {
		t.Fatalf("restored has_reader_gate = %d, want 1", hasGate)
	}
	if strings.Contains(publicText, "BACKUP_SECRET_TEXT") {
		t.Fatalf("restored public_text leaked secret: %q", publicText)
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
		}
		fileContents[f.Name] = buf
		order = append(order, f.Name)
	}
	if corruptBuf, ok := fileContents["db/posts.jsonl"]; ok {
		sum := sha256.Sum256(corruptBuf)
		for i := range manifest.Files {
			if manifest.Files[i].Path == "db/posts.jsonl" {
				manifest.Files[i].SHA256 = hex.EncodeToString(sum[:])
				manifest.Files[i].Size = int64(len(corruptBuf))
			}
		}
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
