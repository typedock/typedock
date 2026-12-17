package seo

import (
	"log/slog"
	"net/http"
)

// Register mounts XML sitemaps, RSS 2.0 feeds, robots.txt, and llms.txt onto mux.
func (s *Service) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /sitemap.xml", func(w http.ResponseWriter, r *http.Request) {
		s.writeXML(w, r, s.RenderSitemapIndex)
	})
	mux.HandleFunc("GET /sitemap-posts.xml", func(w http.ResponseWriter, r *http.Request) {
		s.writeXML(w, r, s.RenderPostsSitemap)
	})
	mux.HandleFunc("GET /sitemap-pages.xml", func(w http.ResponseWriter, r *http.Request) {
		s.writeXML(w, r, s.RenderPagesSitemap)
	})
	mux.HandleFunc("GET /sitemap-taxonomies.xml", func(w http.ResponseWriter, r *http.Request) {
		s.writeXML(w, r, s.RenderTaxonomiesSitemap)
	})
	mux.HandleFunc("GET /sitemap-sources.xml", func(w http.ResponseWriter, r *http.Request) {
		s.writeXML(w, r, s.RenderSourcesSitemap)
	})

	feedHandler := func(w http.ResponseWriter, r *http.Request) {
		data, err := s.RenderRSS(r)
		if err != nil {
			http.Error(w, "failed to render feed", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=300")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	}
	mux.HandleFunc("GET /feed", feedHandler)
	mux.HandleFunc("GET /feed.xml", feedHandler)
	mux.HandleFunc("GET /rss.xml", feedHandler)

	mux.HandleFunc("GET /robots.txt", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=300")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(s.RenderRobotsTxt(r)))
	})

	mux.HandleFunc("GET /llms.txt", func(w http.ResponseWriter, r *http.Request) {
		body, err := s.RenderLlmsTxt(r)
		if err != nil {
			http.Error(w, "failed to render llms.txt", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=300")
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write([]byte(body)); err != nil {
			slog.Debug("write llms.txt failed", "err", err)
		}
	})
}

func (s *Service) writeXML(w http.ResponseWriter, r *http.Request, fn func(*http.Request) ([]byte, error)) {
	data, err := fn(r)
	if err != nil {
		http.Error(w, "failed to render sitemap", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=300")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}
