package db

import (
	"database/sql"
	"errors"
	"fmt"
)

func migrateTranslationGroups(d *DB) error {
	if _, err := d.Exec(TranslateDDL(d.Driver, `
		CREATE TABLE IF NOT EXISTS translation_groups (
			id VARCHAR(36) PRIMARY KEY,
			post_type VARCHAR(20) NOT NULL,
			UNIQUE (id, post_type)
		)
	`)); err != nil {
		return fmt.Errorf("create translation groups: %w", err)
	}
	if _, err := d.Exec(`
		INSERT INTO translation_groups (id, post_type)
		SELECT DISTINCT p.translation_group_id, p.post_type FROM posts p
		WHERE NOT EXISTS (SELECT 1 FROM translation_groups g WHERE g.id = p.translation_group_id)
	`); err != nil {
		return fmt.Errorf("backfill translation groups: %w", err)
	}

	if d.Driver == "sqlite" || d.Driver == "libsql" {
		// SQLite and Hrana cannot add a composite foreign key to an existing
		// table. These guards enforce the relationship without rebuilding posts.
		for _, stmt := range []string{
			`CREATE TRIGGER IF NOT EXISTS posts_group_insert BEFORE INSERT ON posts
			 WHEN NOT EXISTS (SELECT 1 FROM translation_groups
			      WHERE id = NEW.translation_group_id AND post_type = NEW.post_type)
			 BEGIN SELECT RAISE(ABORT, 'invalid post translation group'); END`,
			`CREATE TRIGGER IF NOT EXISTS posts_group_update BEFORE UPDATE OF translation_group_id, post_type ON posts
			 WHEN NOT EXISTS (SELECT 1 FROM translation_groups
			      WHERE id = NEW.translation_group_id AND post_type = NEW.post_type)
			 BEGIN SELECT RAISE(ABORT, 'invalid post translation group'); END`,
			`CREATE TRIGGER IF NOT EXISTS translation_group_delete BEFORE DELETE ON translation_groups
			 WHEN EXISTS (SELECT 1 FROM posts WHERE translation_group_id = OLD.id)
			 BEGIN SELECT RAISE(ABORT, 'translation group is in use'); END`,
			`CREATE TRIGGER IF NOT EXISTS translation_group_update BEFORE UPDATE OF id, post_type ON translation_groups
			 WHEN (NEW.id <> OLD.id OR NEW.post_type <> OLD.post_type)
			      AND EXISTS (SELECT 1 FROM posts WHERE translation_group_id = OLD.id)
			 BEGIN SELECT RAISE(ABORT, 'translation group is in use'); END`,
		} {
			if _, err := d.Exec(stmt); err != nil {
				return fmt.Errorf("create translation group guard: %w", err)
			}
		}
		return nil
	}

	constraints := []struct{ name, ddl string }{
		{"fk_posts_translation_group", `ALTER TABLE posts ADD CONSTRAINT fk_posts_translation_group
			FOREIGN KEY (translation_group_id, post_type) REFERENCES translation_groups (id, post_type)`},
		{"ck_posts_translation_group", `ALTER TABLE posts ADD CONSTRAINT ck_posts_translation_group
			CHECK (translation_group_id IS NOT NULL)`},
	}
	currentSchema := "current_schema()"
	if d.Driver == "mysql" {
		currentSchema = "DATABASE()"
	}
	for _, constraint := range constraints {
		var exists int
		err := d.QueryRow(`SELECT 1 FROM information_schema.table_constraints
		          WHERE table_schema = `+currentSchema+` AND table_name = 'posts' AND constraint_name = ?`,
			constraint.name).Scan(&exists)
		if err == nil {
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("check constraint %s: %w", constraint.name, err)
		}
		if _, err := d.Exec(constraint.ddl); err != nil {
			return fmt.Errorf("add constraint %s: %w", constraint.name, err)
		}
	}
	return nil
}

// AddTranslationGroup registers a new translation group's content kind.
func (d *DB) AddTranslationGroup(id, postType string) error {
	_, err := d.Exec(`INSERT INTO translation_groups (id, post_type) VALUES (?, ?)`, id, postType)
	return err
}

// RemoveUnusedTranslationGroup cleans up an allocation when saving its first post failed.
func (d *DB) RemoveUnusedTranslationGroup(id string) error {
	_, err := d.Exec(`DELETE FROM translation_groups WHERE id = ?
		AND NOT EXISTS (SELECT 1 FROM posts WHERE translation_group_id = ?)`, id, id)
	return err
}
