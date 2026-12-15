// Command server runs the wallpapers HTTP service: it serves the web UI,
// JSON API, and metrics endpoint backed by the wallpapers SQLite database.
package main

import (
	"context"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	chi "github.com/go-chi/chi/v5"
	"github.com/go-chi/cors"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/unrolled/render"
	"github.com/unrolled/secure"
	"go.icco.me/gutil/etag"
	"go.icco.me/gutil/logging"
	"go.icco.me/gutil/tracing"
	"go.icco.me/wallpapers/cmd/server/static"
	"go.icco.me/wallpapers/db"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	otelprom "go.opentelemetry.io/otel/exporters/prometheus"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	semconv "go.opentelemetry.io/otel/semconv/v1.40.0"
	"go.uber.org/zap"
)

const (
	service = "walls"

	jsonErrorKey = "error"

	// csp allows the jsDelivr Tailwind and DaisyUI builds, the unpkg web-vitals module, and imgix images.
	csp = "default-src 'none'; script-src 'self' https://cdn.jsdelivr.net https://unpkg.com; style-src 'self' 'unsafe-inline' https://cdn.jsdelivr.net; img-src 'self' data: https://images.natwelch.com; connect-src https://reportd.natwelch.com; base-uri 'none'; form-action 'self'; frame-ancestors 'none'; report-to default"
)

var (
	log = logging.Must(logging.NewLogger(service))

	// Renderer is the default JSON/HTML renderer.
	Renderer = render.New(render.Options{
		Charset:                   "UTF-8",
		DisableHTTPErrorRendering: false,
		Extensions:                []string{".tmpl", ".html"},
		IndentJSON:                false,
		IndentXML:                 true,
		RequirePartials:           false,
		Funcs:                     []template.FuncMap{template.FuncMap{}},
	})

	database *db.DB

	indexTemplate       *template.Template
	detailTemplate      *template.Template
	resolutionsTemplate *template.Template
	colorsTemplate      *template.Template
	tagsTemplate        *template.Template
)

// PageData holds data passed to the index template
type PageData struct {
	Query  string
	Images []*db.Image
}

// DetailPageData holds data passed to the detail template
type DetailPageData struct {
	Image *db.Image
}

// ResolutionsPageData holds data passed to the resolutions template
type ResolutionsPageData struct {
	Resolutions []db.ResolutionEntry
}

// ColorsPageData holds data passed to the colors template
type ColorsPageData struct {
	Colors []db.ColorEntry
}

// TagsPageData holds data passed to the tags template
type TagsPageData struct {
	Tags []db.TagEntry
}

// newSecure builds the security-header middleware.
func newSecure() *secure.Secure {
	return secure.New(secure.Options{
		SSLRedirect:           false,
		SSLProxyHeaders:       map[string]string{"X-Forwarded-Proto": "https"},
		FrameDeny:             true,
		ContentTypeNosniff:    true,
		BrowserXssFilter:      true,
		ReferrerPolicy:        "no-referrer",
		FeaturePolicy:         "geolocation 'none'; midi 'none'; sync-xhr 'none'; microphone 'none'; camera 'none'; magnetometer 'none'; gyroscope 'none'; fullscreen 'none'; payment 'none'; usb 'none'",
		ContentSecurityPolicy: csp,
	})
}

// routeTag stamps the chi route pattern onto otelhttp metric labels.
func routeTag(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r)
		labeler, ok := otelhttp.LabelerFromContext(r.Context())
		if !ok {
			return
		}
		if pattern := chi.RouteContext(r.Context()).RoutePattern(); pattern != "" {
			labeler.Add(semconv.HTTPRoute(pattern))
		}
	})
}

// loadTemplate parses layout.tmpl and the named page file into a single template set.
func loadTemplate(name string) (*template.Template, error) {
	layoutContent, err := static.Assets.ReadFile("layout.tmpl")
	if err != nil {
		return nil, fmt.Errorf("read layout.tmpl: %w", err)
	}
	pageContent, err := static.Assets.ReadFile(name + ".tmpl")
	if err != nil {
		return nil, fmt.Errorf("read %s.tmpl: %w", name, err)
	}
	funcs := template.FuncMap{
		"currentYear": func() int { return time.Now().Year() },
	}
	t := template.New("layout").Funcs(funcs)
	if t, err = t.Parse(string(layoutContent)); err != nil {
		return nil, fmt.Errorf("parse layout.tmpl: %w", err)
	}
	if t, err = t.Parse(string(pageContent)); err != nil {
		return nil, fmt.Errorf("parse %s.tmpl: %w", name, err)
	}
	return t, nil
}

func main() {
	shutdownTracer, err := tracing.Init(context.Background(), service)
	if err != nil {
		log.Fatalw("tracing init", zap.Error(err))
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := shutdownTracer(shutdownCtx); err != nil {
			log.Warnw("tracing shutdown", zap.Error(err))
		}
	}()

	port := "8080"
	if fromEnv := os.Getenv("PORT"); fromEnv != "" {
		port = fromEnv
	}
	log.Infow("Starting up", "host", fmt.Sprintf("http://localhost:%s", port))

	registry := prometheus.NewRegistry()
	exporter, err := otelprom.New(otelprom.WithRegisterer(registry))
	if err != nil {
		log.Fatalw("otel prometheus exporter", zap.Error(err))
	}
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(exporter))
	otel.SetMeterProvider(mp)
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := mp.Shutdown(shutdownCtx); err != nil {
			log.Warnw("meter provider shutdown", zap.Error(err))
		}
	}()

	if indexTemplate, err = loadTemplate("index"); err != nil {
		log.Fatalw("failed to load index template", zap.Error(err))
	}
	if detailTemplate, err = loadTemplate("detail"); err != nil {
		log.Fatalw("failed to load detail template", zap.Error(err))
	}
	if resolutionsTemplate, err = loadTemplate("resolutions"); err != nil {
		log.Fatalw("failed to load resolutions template", zap.Error(err))
	}
	if colorsTemplate, err = loadTemplate("colors"); err != nil {
		log.Fatalw("failed to load colors template", zap.Error(err))
	}
	if tagsTemplate, err = loadTemplate("tags"); err != nil {
		log.Fatalw("failed to load tags template", zap.Error(err))
	}

	database, err = db.Open(db.DefaultDBPath())
	if err != nil {
		log.Warnw("could not open database, search will be unavailable", zap.Error(err))
	} else {
		defer func() {
			if cerr := database.Close(); cerr != nil {
				log.Errorw("failed to close database", zap.Error(cerr))
			}
		}()
		// Migrations are owned by the uploader; the read-only server skips them.
	}

	secureMiddleware := newSecure()

	r := chi.NewRouter()
	r.Use(etag.Handler(false))
	r.Use(logging.Middleware(log.Desugar()))
	r.Use(routeTag)
	r.Use(secureMiddleware.Handler)

	crs := cors.New(cors.Options{
		AllowCredentials:   false,
		OptionsPassthrough: false,
		AllowedOrigins:     []string{"*"},
		AllowedMethods:     []string{"GET", "OPTIONS"},
		AllowedHeaders:     []string{"Accept", "Authorization", "Content-Type"},
		ExposedHeaders:     []string{"Link"},
		MaxAge:             300, // Maximum value not ignored by any of major browsers
	})
	r.Use(crs.Handler)

	r.Use(func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("report-to", `{"group":"default","max_age":10886400,"endpoints":[{"url":"https://reportd.natwelch.com/report/wallpapers"}]}`)
			w.Header().Set("reporting-endpoints", `default="https://reportd.natwelch.com/reporting/wallpapers"`)

			h.ServeHTTP(w, r)
		})
	})

	r.Get("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if _, err := w.Write([]byte("hi.")); err != nil {
			logging.FromContext(r.Context()).Errorw("error writing healthz", zap.Error(err))
		}
	})

	r.Method(http.MethodGet, "/metrics", promhttp.HandlerFor(registry, promhttp.HandlerOpts{}))

	r.Handle("/js/*", http.FileServer(http.FS(static.Assets)))
	r.Handle("/favicon.ico", http.FileServer(http.FS(static.Assets)))
	r.Handle("/robots.txt", http.FileServer(http.FS(static.Assets)))

	r.Get("/", func(w http.ResponseWriter, r *http.Request) {
		l := logging.FromContext(r.Context())
		query := r.URL.Query().Get("q")

		if database == nil {
			l.Errorw("database not available")
			http.Error(w, "Service unavailable", http.StatusServiceUnavailable)
			return
		}

		var images []*db.Image
		var err error

		if query != "" {
			images, err = database.WithContext(r.Context()).Search(query)
		} else {
			images, err = database.WithContext(r.Context()).GetAll()
		}
		if err != nil {
			l.Errorw("error fetching images", "query", query, zap.Error(err))
			http.Error(w, "Retrieval error", http.StatusInternalServerError)
			return
		}

		data := PageData{
			Query:  query,
			Images: images,
		}

		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err := indexTemplate.Execute(w, data); err != nil {
			l.Errorw("error rendering template", zap.Error(err))
		}
	})

	r.Get("/all.json", func(w http.ResponseWriter, r *http.Request) {
		l := logging.FromContext(r.Context())
		if database == nil {
			l.Errorw("database not available")
			if err := Renderer.JSON(w, 503, map[string]string{jsonErrorKey: "service unavailable"}); err != nil {
				l.Errorw("error rendering unavailable", zap.Error(err))
			}
			return
		}

		images, err := database.WithContext(r.Context()).GetAll()
		if err != nil {
			l.Errorw("error during get all", zap.Error(err))
			if err := Renderer.JSON(w, 500, map[string]string{jsonErrorKey: "retrieval error"}); err != nil {
				l.Errorw("error during get all render", zap.Error(err))
			}
			return
		}

		if err := Renderer.JSON(w, http.StatusOK, images); err != nil {
			l.Errorw("error during get all success render", zap.Error(err))
		}
	})

	r.Get("/image/{filename}", func(w http.ResponseWriter, r *http.Request) {
		l := logging.FromContext(r.Context())
		filename := chi.URLParam(r, "filename")

		if filename == "" {
			http.Error(w, "Filename required", http.StatusBadRequest)
			return
		}

		if database == nil {
			l.Errorw("database not available")
			http.Error(w, "Service unavailable", http.StatusServiceUnavailable)
			return
		}

		img, err := database.WithContext(r.Context()).GetByFilename(filename)
		if err != nil {
			l.Errorw("error fetching from database", "filename", filename, zap.Error(err))
			http.Error(w, "Retrieval error", http.StatusInternalServerError)
			return
		}

		if img == nil {
			http.Error(w, "Image not found", http.StatusNotFound)
			return
		}

		data := DetailPageData{
			Image: img,
		}

		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err := detailTemplate.Execute(w, data); err != nil {
			l.Errorw("error rendering detail template", zap.Error(err))
		}
	})

	r.Get("/resolutions", func(w http.ResponseWriter, r *http.Request) {
		l := logging.FromContext(r.Context())
		if database == nil {
			l.Errorw("database not available")
			http.Error(w, "Service unavailable", http.StatusServiceUnavailable)
			return
		}
		resolutions, err := database.WithContext(r.Context()).GetResolutions()
		if err != nil {
			l.Errorw("error fetching resolutions", zap.Error(err))
			http.Error(w, "Retrieval error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err := resolutionsTemplate.Execute(w, ResolutionsPageData{Resolutions: resolutions}); err != nil {
			l.Errorw("error rendering resolutions template", zap.Error(err))
		}
	})

	r.Get("/colors", func(w http.ResponseWriter, r *http.Request) {
		l := logging.FromContext(r.Context())
		if database == nil {
			l.Errorw("database not available")
			http.Error(w, "Service unavailable", http.StatusServiceUnavailable)
			return
		}
		colors, err := database.WithContext(r.Context()).GetColors()
		if err != nil {
			l.Errorw("error fetching colors", zap.Error(err))
			http.Error(w, "Retrieval error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err := colorsTemplate.Execute(w, ColorsPageData{Colors: colors}); err != nil {
			l.Errorw("error rendering colors template", zap.Error(err))
		}
	})

	r.Get("/tags", func(w http.ResponseWriter, r *http.Request) {
		l := logging.FromContext(r.Context())
		if database == nil {
			l.Errorw("database not available")
			http.Error(w, "Service unavailable", http.StatusServiceUnavailable)
			return
		}
		tags, err := database.WithContext(r.Context()).GetTags()
		if err != nil {
			l.Errorw("error fetching tags", zap.Error(err))
			http.Error(w, "Retrieval error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err := tagsTemplate.Execute(w, TagsPageData{Tags: tags}); err != nil {
			l.Errorw("error rendering tags template", zap.Error(err))
		}
	})

	r.Get("/search", func(w http.ResponseWriter, r *http.Request) {
		l := logging.FromContext(r.Context())
		query := r.URL.Query().Get("q")

		if database == nil {
			l.Errorw("search unavailable, database not connected")
			if err := Renderer.JSON(w, 503, map[string]string{jsonErrorKey: "search unavailable"}); err != nil {
				l.Errorw("error rendering search error", zap.Error(err))
			}
			return
		}

		images, err := database.WithContext(r.Context()).Search(query)
		if err != nil {
			l.Errorw("error during search", "query", query, zap.Error(err))
			if err := Renderer.JSON(w, 500, map[string]string{jsonErrorKey: "search error"}); err != nil {
				l.Errorw("error rendering search error", zap.Error(err))
			}
			return
		}

		if err := Renderer.JSON(w, http.StatusOK, images); err != nil {
			l.Errorw("error rendering search results", zap.Error(err))
		}
	})

	handler := otelhttp.NewHandler(r, service,
		otelhttp.WithFilter(func(req *http.Request) bool {
			return req.URL.Path != "/metrics" && req.URL.Path != "/healthz"
		}),
	)

	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	// Serve until a termination signal, then drain gracefully.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Errorw("http server exited", zap.Error(err))
			stop() // unblock main so deferred cleanup runs
		}
	}()

	<-ctx.Done()
	log.Infow("shutting down")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Errorw("graceful shutdown failed", zap.Error(err))
	}
}
