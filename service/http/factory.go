// SPDX-License-Identifier: MPL-2.0

package http

import (
	"context"
	"errors"
	iofs "io/fs"
	"net/http"
	"path"
	"strings"

	contextapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/fs"
	"github.com/wippyai/runtime/api/function"
	"github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/api/runtime"
	config "github.com/wippyai/runtime/api/service/http"
)

// newRequestContext creates a RequestContext for the request.
// Note: We don't pool RequestContext because the Lua worker may still be
// accessing it after the HTTP handler returns (e.g., when request is canceled
// but the pool worker is still executing). Pooling would cause races.
func newRequestContext(r *http.Request, w http.ResponseWriter) *config.RequestContext {
	ctx := &config.RequestContext{}
	ctx.SetRequest(r)
	ctx.SetResponseWriter(w)
	ctx.ResetHandled()
	return ctx
}

// EndpointFactory creates HTTP handlers for function endpoints
type EndpointFactory struct {
	funcs function.Registry
}

// Ensure EndpointFactory implements EndpointFactoryAPI
var _ EndpointFactoryAPI = (*EndpointFactory)(nil)

// NewEndpointFactory creates a new endpoint factory instance with the provided function registry
func NewEndpointFactory(funcs function.Registry) (*EndpointFactory, error) {
	if funcs == nil {
		return nil, ErrFunctionRegistryRequired
	}
	return &EndpointFactory{
		funcs: funcs,
	}, nil
}

// CreateHandler creates an HTTP handler from the provided endpoint configuration
func (f *EndpointFactory) CreateHandler(_ context.Context, cfg *config.EndpointConfig) (http.Handler, error) {
	if err := cfg.Validate(); err != nil {
		return nil, NewInvalidEndpointConfigError(err)
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The execution runs in the request frame created by the server handler wrapper.
		execCtx, cancel := context.WithCancelCause(r.Context())
		defer cancel(nil)

		rCtx := newRequestContext(r, w)
		// A streaming response ends its execution once the server begins its shutdown.
		rCtx.SetStreamStart(func() (<-chan struct{}, error) {
			shuttingDown, err := config.ServerShutdown(execCtx)
			if err != nil {
				return nil, err
			}
			go config.WatchServerShutdown(execCtx, cancel, shuttingDown)
			return shuttingDown, nil
		})

		// Seal the frame context before calling the function
		// This allows middleware to set values (actor, etc.) in unsealed frame
		// while preventing request context from leaking to child functions
		fc := contextapi.FrameFromContext(execCtx)
		if fc != nil {
			fc.Seal()
		}

		// Create task with request context as pairs (not in frame)
		// This prevents request context from leaking to child function calls
		// Note: We don't pre-read the body here - the Lua function can access it
		// via req:body() or req:stream() as needed
		task := runtime.Task{
			ID: cfg.Func,
			Context: []contextapi.Pair{
				{Key: config.RequestKey(), Value: rCtx},
			},
		}

		result, err := f.funcs.Call(execCtx, task)
		// A handler may select a status without writing a body (e.g. 204).
		rCtx.CommitResponseStatus()
		if err != nil {
			if !rCtx.ResponseHandled() {
				http.Error(w, err.Error(), http.StatusInternalServerError)
			}
			return
		}

		if rCtx.ResponseHandled() {
			return
		}

		if result == nil {
			http.Error(w, "received nil result", http.StatusInternalServerError)
			return
		}
		if result.Error != nil {
			http.Error(w, result.Error.Error(), http.StatusInternalServerError)
			return
		}

		// If function returned a result payload, write it as JSON response
		if result.Value != nil && !rCtx.ResponseHandled() {
			w.Header().Set("Content-Type", "application/json")
			if data, ok := result.Value.Data().([]byte); ok {
				_, _ = w.Write(data)
			}
			return
		}

		if !rCtx.ResponseHandled() {
			http.Error(w, "no response sent", http.StatusInternalServerError)
		}
	}), nil
}

// SPAHandler implements http.Handler to serve a Single Page Application
type SPAHandler struct {
	fs        http.FileSystem
	indexPath string
}

// NewSPAHandler creates a new handler for SPA serving with fallback to index file
func NewSPAHandler(fsys fs.FS, indexPath string) http.Handler {
	return &SPAHandler{
		fs:        http.FS(fsys),
		indexPath: indexPath,
	}
}

// ServeHTTP handles HTTP requests for SPA applications
// It serves static files directly when found, or falls back to the index file
func (h *SPAHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Clean the path to prevent directory traversal
	urlPath := path.Clean(r.URL.Path)

	// Try serving the exact file first
	if file, err := h.fs.Open(strings.TrimPrefix(urlPath, "/")); err == nil {
		_ = file.Close()
		// File exists, serve it directly
		http.FileServer(h.fs).ServeHTTP(w, r)
		return
	}

	// For all other routes, serve the index.html
	file, err := h.fs.Open(h.indexPath)
	if err != nil {
		http.Error(w, "index file not found", http.StatusInternalServerError)
		return
	}
	defer func() { _ = file.Close() }()

	// Get file info for modification time
	info, err := file.Stat()
	if err != nil {
		http.Error(w, "failed to get index stats", http.StatusInternalServerError)
		return
	}

	// Set appropriate headers
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	http.ServeContent(w, r, h.indexPath, info.ModTime(), file)
}

// StaticFactory creates HTTP handlers for static file serving
type StaticFactory struct {
	fsReg             fs.Registry
	middlewareFactory MiddlewareAPI
}

// Ensure StaticFactory implements StaticFactoryAPI
var _ StaticFactoryAPI = (*StaticFactory)(nil)

// NewStaticFactory creates a new static file factory instance with the provided filesystem registry
func NewStaticFactory(fsReg fs.Registry, middlewareFactory MiddlewareAPI) (*StaticFactory, error) {
	if fsReg == nil {
		return nil, ErrFilesystemRegistryRequired
	}
	if middlewareFactory == nil {
		return nil, ErrMiddlewareFactoryRequired
	}
	return &StaticFactory{
		fsReg:             fsReg,
		middlewareFactory: middlewareFactory,
	}, nil
}

// CreateHandler creates an HTTP handler from the provided static file configuration
func (f *StaticFactory) CreateHandler(_ context.Context, cfg *config.StaticConfig) (http.Handler, error) {
	if err := cfg.Validate(); err != nil {
		return nil, NewInvalidStaticConfigError(err)
	}

	if _, ok := f.fsReg.GetFS(cfg.FS.String()); !ok {
		return nil, NewFilesystemNotFoundError(cfg.FS.String())
	}
	if cfg.StaticOptions.SPA && cfg.StaticOptions.IndexFile == "" {
		return nil, ErrIndexFileRequired
	}

	// Do not retain a filesystem instance here. fs.directory and fs.embed can
	// publish a replacement through the filesystem registry while this HTTP
	// mount remains live. Resolving the current instance per request makes the
	// mount observe that event instead of serving a closed or stale filesystem.
	var handler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fsys, ok := f.fsReg.GetFS(cfg.FS.String())
		if !ok {
			http.NotFound(w, r)
			return
		}
		newStaticContentHandler(fsys, cfg).ServeHTTP(w, r)
	})
	if cfg.StaticOptions.CacheControl != "" {
		handler = wrapWithCacheControl(handler, cfg.StaticOptions.CacheControl)
	}

	// Apply middleware once around the dynamic filesystem resolver.
	if len(cfg.Middleware) > 0 {
		middlewareHandlers := make([]func(http.Handler) http.Handler, len(cfg.Middleware))
		for i, name := range cfg.Middleware {
			mw, err := f.middlewareFactory.CreateMiddleware(name, cfg.Options)
			if err != nil {
				return nil, NewMiddlewareCreateError(name, err)
			}
			middlewareHandlers[i] = mw
		}

		for i := len(middlewareHandlers) - 1; i >= 0; i-- {
			handler = middlewareHandlers[i](handler)
		}
	}

	return handler, nil
}

// newStaticContentHandler creates a content handler for one filesystem
// generation. Callers should resolve that generation from the registry at the
// boundary where a request is served.
func newStaticContentHandler(fsys fs.FS, cfg *config.StaticConfig) http.Handler {
	if superseded, ok := fsys.(fs.SupersededFS); ok {
		fsys = supersededFallbackFS{FS: fsys, superseded: superseded}
	}
	if cfg.StaticOptions.SPA {
		return NewSPAHandler(fsys, cfg.StaticOptions.IndexFile)
	}

	handler := http.FileServer(http.FS(fsys))
	if cfg.Path != "" && cfg.Path != "/" {
		handler = http.StripPrefix(cfg.Path, handler)
	}

	return handler
}

// supersededFallbackFS serves a file that the current filesystem generation
// no longer carries from the generations it replaced. A document that loaded
// its entry module before an update keeps its deferred imports; a path the
// current generation carries is always served from that generation.
type supersededFallbackFS struct {
	fs.FS
	superseded fs.SupersededFS
}

func (f supersededFallbackFS) Open(name string) (iofs.File, error) {
	file, err := f.FS.Open(name)
	if err == nil || !errors.Is(err, iofs.ErrNotExist) {
		return file, err
	}
	if previous, previousErr := f.superseded.OpenSuperseded(name); previousErr == nil {
		return previous, nil
	}
	return nil, err
}

// ServerFactory creates HTTP server instances
type ServerFactory struct {
	middlewareFactory MiddlewareAPI
}

// NewServerFactory creates a new server factory instance
func NewServerFactory(middlewareFactory MiddlewareAPI) *ServerFactory {
	return &ServerFactory{
		middlewareFactory: middlewareFactory,
	}
}

// CreateServer creates a new HTTP server from the provided configuration
func (f *ServerFactory) CreateServer(id registry.ID, cfg *config.ServerConfig) (Server, error) {
	return NewServerService(id, cfg, f.middlewareFactory)
}

// wrapWithCacheControl wraps an HTTP handler with Cache-Control header
func wrapWithCacheControl(h http.Handler, cacheControl string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", cacheControl)
		h.ServeHTTP(w, r)
	})
}
