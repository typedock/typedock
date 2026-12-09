package native

import (
	"strings"
	"testing"
)

func TestWordPressPartialImportStillRecordsDuplicateGuard(t *testing.T) {
	mgr, _, database, _, _ := setupNativeTestEnv(t)
	wp := NewWordPressImportPlugin()
	mgr.RegisterNative(wp)
	if err := mgr.Enable("import-wordpress"); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`CREATE TRIGGER reject_import_tag BEFORE INSERT ON post_tags
		BEGIN SELECT RAISE(ABORT, 'tag write failed'); END`); err != nil {
		t.Fatal(err)
	}
	wxr := `<rss xmlns:wp="http://wordpress.org/export/1.2/"><channel><item>
		<title>Partly imported</title><wp:post_id>123</wp:post_id><wp:post_type>post</wp:post_type>
		<wp:status>publish</wp:status><category domain="post_tag">Tag</category>
		</item></channel></rss>`
	report, err := wp.ImportWXR(strings.NewReader(wxr), "")
	if err != nil || report.Imported != 1 || len(report.Errors) != 1 || !strings.Contains(report.Errors[0], "Content saved") {
		t.Fatalf("partial import = (%+v, %v)", report, err)
	}
	retried, err := wp.ImportWXR(strings.NewReader(wxr), "")
	if err != nil || retried.Imported != 0 || retried.Skipped != 1 {
		t.Fatalf("retry duplicated saved content: (%+v, %v)", retried, err)
	}
}
