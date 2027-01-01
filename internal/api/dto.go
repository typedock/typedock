package api

import (
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/media"
)

// PostDTO is the stable snake_case REST API v1 representation of a post or page.
// Internal fields such as public_text are intentionally omitted.
type PostDTO struct {
	ID                 string        `json:"id"`
	Slug               string        `json:"slug"`
	Title              string        `json:"title"`
	Body               string        `json:"body"`
	BodyMarkdown       string        `json:"body_markdown,omitempty"`
	Excerpt            string        `json:"excerpt"`
	PostType           string        `json:"post_type"`
	Status             string        `json:"status"`
	AuthorID           string        `json:"author_id"`
	AuthorName         string        `json:"author_name,omitempty"`
	AuthorSlug         string        `json:"author_slug,omitempty"`
	ParentID           string        `json:"parent_id,omitempty"`
	SortOrder          int           `json:"sort_order"`
	Template           string        `json:"template,omitempty"`
	Layout             string        `json:"layout,omitempty"`
	Locale             string        `json:"locale"`
	TranslationGroupID string        `json:"translation_group_id,omitempty"`
	PublishedAt        string        `json:"published_at,omitempty"`
	ScheduledAt        string        `json:"scheduled_at,omitempty"`
	CreatedAt          string        `json:"created_at"`
	UpdatedAt          string        `json:"updated_at"`
	OGImageID          string        `json:"og_image_id,omitempty"`
	OGImageURL         string        `json:"og_image_url,omitempty"`
	SEOTitle           string        `json:"seo_title,omitempty"`
	MetaDescription    string        `json:"meta_description,omitempty"`
	CanonicalURL       string        `json:"canonical_url,omitempty"`
	Robots             string        `json:"robots,omitempty"`
	HasReaderGate      bool          `json:"has_reader_gate"`
	Version            int           `json:"version"`
	Categories         []CategoryDTO `json:"categories,omitempty"`
	Tags               []TagDTO      `json:"tags,omitempty"`
}

// CategoryDTO is the stable snake_case REST API v1 representation of a category.
type CategoryDTO struct {
	ID          string `json:"id"`
	Slug        string `json:"slug"`
	Name        string `json:"name"`
	Description string `json:"description"`
	ParentID    string `json:"parent_id,omitempty"`
	Locale      string `json:"locale"`
	SortOrder   int    `json:"sort_order"`
	PostCount   int    `json:"post_count"`
	CreatedAt   string `json:"created_at"`
}

// TagDTO is the stable snake_case REST API v1 representation of a tag.
type TagDTO struct {
	ID        string `json:"id"`
	Slug      string `json:"slug"`
	Name      string `json:"name"`
	Locale    string `json:"locale"`
	PostCount int    `json:"post_count"`
	CreatedAt string `json:"created_at"`
}

// RevisionDTO is the stable snake_case REST API v1 representation of a post revision.
type RevisionDTO struct {
	ID           string `json:"id"`
	PostID       string `json:"post_id"`
	Title        string `json:"title"`
	Body         string `json:"body"`
	BodyMarkdown string `json:"body_markdown,omitempty"`
	AuthorID     string `json:"author_id,omitempty"`
	CreatedAt    string `json:"created_at"`
}

// MediaVariantDTO is the public representation of a generated media variant/thumbnail.
type MediaVariantDTO struct {
	Name     string `json:"name"`
	URL      string `json:"url"`
	MimeType string `json:"mime_type"`
	Width    int    `json:"width"`
	Height   int    `json:"height"`
	FileSize int64  `json:"file_size"`
}

// MediaDTO is the stable snake_case REST API v1 representation of a media item.
// Internal storage fields (path, storage_driver, storage_key) are omitted.
type MediaDTO struct {
	ID               string            `json:"id"`
	URL              string            `json:"url"`
	CanonicalURL     string            `json:"canonical_url,omitempty"`
	ThumbnailURL     string            `json:"thumbnail_url"`
	Variants         []MediaVariantDTO `json:"variants,omitempty"`
	OriginalFilename string            `json:"original_filename"`
	MimeType         string            `json:"mime_type"`
	FileSize         int64             `json:"file_size"`
	Width            int               `json:"width"`
	Height           int               `json:"height"`
	AltText          string            `json:"alt_text"`
	Caption          string            `json:"caption"`
	Folder           string            `json:"folder"`
	Tags             []string          `json:"tags,omitempty"`
	UploadedBy       string            `json:"uploaded_by"`
	CreatedAt        string            `json:"created_at"`
}

func toPostDTO(p *content.Post) *PostDTO {
	if p == nil {
		return nil
	}
	dto := &PostDTO{
		ID:                 p.ID,
		Slug:               p.Slug,
		Title:              p.Title,
		Body:               p.Body,
		BodyMarkdown:       p.BodyMarkdown,
		Excerpt:            p.Excerpt,
		PostType:           p.PostType,
		Status:             p.Status,
		AuthorID:           p.AuthorID,
		AuthorName:         p.AuthorName,
		AuthorSlug:         p.AuthorSlug,
		ParentID:           p.ParentID,
		SortOrder:          p.SortOrder,
		Template:           p.Template,
		Layout:             p.Layout,
		Locale:             p.Locale,
		TranslationGroupID: p.TranslationGroupID,
		PublishedAt:        p.PublishedAt,
		ScheduledAt:        p.ScheduledAt,
		CreatedAt:          p.CreatedAt,
		UpdatedAt:          p.UpdatedAt,
		OGImageID:          p.OGImageID,
		OGImageURL:         p.OGImageURL,
		SEOTitle:           p.SEOTitle,
		MetaDescription:    p.MetaDescription,
		CanonicalURL:       p.CanonicalURL,
		Robots:             p.Robots,
		HasReaderGate:      p.HasReaderGate,
		Version:            p.Version,
	}
	if len(p.Categories) > 0 {
		dto.Categories = make([]CategoryDTO, 0, len(p.Categories))
		for _, c := range p.Categories {
			if c != nil {
				dto.Categories = append(dto.Categories, *toCategoryDTO(c))
			}
		}
	}
	if len(p.Tags) > 0 {
		dto.Tags = make([]TagDTO, 0, len(p.Tags))
		for _, tg := range p.Tags {
			if tg != nil {
				dto.Tags = append(dto.Tags, *toTagDTO(tg))
			}
		}
	}
	return dto
}

func toPostDTOs(list []*content.Post) []*PostDTO {
	out := make([]*PostDTO, 0, len(list))
	for _, p := range list {
		if p != nil {
			out = append(out, toPostDTO(p))
		}
	}
	return out
}

func toCategoryDTO(c *content.Category) *CategoryDTO {
	if c == nil {
		return nil
	}
	return &CategoryDTO{
		ID:          c.ID,
		Slug:        c.Slug,
		Name:        c.Name,
		Description: c.Description,
		ParentID:    c.ParentID,
		Locale:      c.Locale,
		SortOrder:   c.SortOrder,
		PostCount:   c.PostCount,
		CreatedAt:   c.CreatedAt,
	}
}

func toCategoryDTOs(list []*content.Category) []*CategoryDTO {
	out := make([]*CategoryDTO, 0, len(list))
	for _, c := range list {
		if c != nil {
			out = append(out, toCategoryDTO(c))
		}
	}
	return out
}

func toTagDTO(t *content.Tag) *TagDTO {
	if t == nil {
		return nil
	}
	return &TagDTO{
		ID:        t.ID,
		Slug:      t.Slug,
		Name:      t.Name,
		Locale:    t.Locale,
		PostCount: t.PostCount,
		CreatedAt: t.CreatedAt,
	}
}

func toTagDTOs(list []*content.Tag) []*TagDTO {
	out := make([]*TagDTO, 0, len(list))
	for _, t := range list {
		if t != nil {
			out = append(out, toTagDTO(t))
		}
	}
	return out
}

func toRevisionDTO(r *content.PostRevision) *RevisionDTO {
	if r == nil {
		return nil
	}
	return &RevisionDTO{
		ID:           r.ID,
		PostID:       r.PostID,
		Title:        r.Title,
		Body:         r.Body,
		BodyMarkdown: r.BodyMarkdown,
		AuthorID:     r.AuthorID,
		CreatedAt:    r.CreatedAt,
	}
}

func toRevisionDTOs(list []*content.PostRevision) []*RevisionDTO {
	out := make([]*RevisionDTO, 0, len(list))
	for _, r := range list {
		if r != nil {
			out = append(out, toRevisionDTO(r))
		}
	}
	return out
}

func toMediaDTO(m *media.Item) *MediaDTO {
	if m == nil {
		return nil
	}
	dto := &MediaDTO{
		ID:               m.ID,
		URL:              m.URL,
		CanonicalURL:     m.CanonicalURL,
		ThumbnailURL:     m.ThumbnailURL,
		OriginalFilename: m.OriginalFilename,
		MimeType:         m.MimeType,
		FileSize:         m.FileSize,
		Width:            m.Width,
		Height:           m.Height,
		AltText:          m.AltText,
		Caption:          m.Caption,
		Folder:           m.Folder,
		Tags:             m.Tags,
		UploadedBy:       m.UploadedBy,
		CreatedAt:        m.CreatedAt,
	}
	if len(m.Variants) > 0 {
		dto.Variants = make([]MediaVariantDTO, 0, len(m.Variants))
		for _, v := range m.Variants {
			dto.Variants = append(dto.Variants, MediaVariantDTO{
				Name:     v.Name,
				URL:      v.URL,
				MimeType: v.MimeType,
				Width:    v.Width,
				Height:   v.Height,
				FileSize: v.FileSize,
			})
		}
	}
	return dto
}

func toMediaDTOs(list []*media.Item) []*MediaDTO {
	out := make([]*MediaDTO, 0, len(list))
	for _, m := range list {
		if m != nil {
			out = append(out, toMediaDTO(m))
		}
	}
	return out
}
