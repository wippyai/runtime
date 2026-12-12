// SPDX-License-Identifier: MPL-2.0

// Package jet provides Jet template engine implementation
package jet

import (
	"bytes"
	"context"
	"sync"
	"sync/atomic"

	"github.com/CloudyKit/jet/v6"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/api/resource"
	templateapi "github.com/wippyai/runtime/api/service/template"
	servicetemplate "github.com/wippyai/runtime/service/template"
)

// Set represents a set of templates with shared configuration
type Set struct {
	dtt     payload.Transcoder
	jetSet  *jet.Set
	loader  *templateLoader
	cache   *compiledCache
	config  *templateapi.SetConfig
	sources map[string]string
	id      registry.ID
	mu      sync.RWMutex
}

// NewSet creates a new template set with the given configuration
func NewSet(id registry.ID, config *templateapi.SetConfig, dtt payload.Transcoder) (*Set, error) {
	if config == nil {
		config = &templateapi.SetConfig{}
	}
	loader := &templateLoader{InMemLoader: jet.NewInMemLoader(), active: make(map[string]int)}

	cache := newCompiledCache()
	options := []jet.Option{jet.WithCache(cache)}

	engine := config.Engine
	if engine.DevelopmentMode {
		options = append(options, jet.InDevelopmentMode())
	}

	if engine.Escape == templateapi.EscapeNone {
		options = append(options, jet.WithSafeWriter(nil))
	}

	if engine.Delimiters.Left != "" && engine.Delimiters.Right != "" {
		options = append(options, jet.WithDelims(
			engine.Delimiters.Left,
			engine.Delimiters.Right,
		))
	}

	// Create the Jet set with the loader and options
	if d := engine.Delimiters; d.CommentLeft != "" && d.CommentRight != "" {
		options = append(options, jet.WithCommentDelims(d.CommentLeft, d.CommentRight))
	}
	if len(engine.Extensions) > 0 {
		// Preserve exact names, including references with an explicit suffix.
		extensions := append([]string{""}, engine.Extensions...)
		options = append(options, jet.WithTemplateNameExtensions(extensions))
	}
	jetSet := jet.NewSet(loader, options...)

	// Add globals
	for key, value := range engine.Globals {
		jetSet.AddGlobal(key, value)
	}

	return &Set{
		id:      id,
		jetSet:  jetSet,
		loader:  loader,
		cache:   cache,
		config:  config,
		dtt:     dtt,
		sources: make(map[string]string),
	}, nil
}

// ID returns the set ID
func (s *Set) ID() registry.ID {
	return s.id
}

// Config returns the set configuration
func (s *Set) Config() *templateapi.SetConfig {
	return s.config
}

// JetSet returns the underlying Jet set for advanced usage
func (s *Set) JetSet() *jet.Set {
	return s.jetSet
}

// AddTemplate adds a new template to the set
func (s *Set) AddTemplate(name string, source string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Check if template already exists
	if _, exists := s.sources[name]; exists {
		return servicetemplate.NewTemplateExistsInSetError(name)
	}

	s.loader.mu.Lock()
	defer s.loader.mu.Unlock()
	s.loader.Set(name, source)
	s.cache.reset()

	// Store the source
	s.sources[name] = source
	return nil
}

// UpdateTemplate updates an existing template in the set
func (s *Set) UpdateTemplate(name string, source string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Check if template exists
	if _, exists := s.sources[name]; !exists {
		return servicetemplate.ErrTemplateNotFound
	}

	s.loader.mu.Lock()
	defer s.loader.mu.Unlock()
	s.loader.Set(name, source)
	s.cache.reset()

	// Update the source
	s.sources[name] = source
	return nil
}

// RemoveTemplate removes a template from the set
func (s *Set) RemoveTemplate(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Check if template exists
	if _, exists := s.sources[name]; !exists {
		return servicetemplate.ErrTemplateNotFound
	}

	s.loader.mu.Lock()
	defer s.loader.mu.Unlock()
	s.loader.Delete(name)
	s.cache.reset()

	// Remove the source
	delete(s.sources, name)
	return nil
}

// GetTemplateSource gets a template source from the set by name
func (s *Set) GetTemplateSource(name string) (string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	source, exists := s.sources[name]
	if !exists {
		return "", servicetemplate.ErrTemplateNotFound
	}

	return source, nil
}

// GetAllTemplates returns all template names and sources in the set
func (s *Set) GetAllTemplates() map[string]string {
	s.mu.RLock()
	defer s.mu.RUnlock()

	// Create a copy to avoid race conditions
	result := make(map[string]string, len(s.sources))
	for name, source := range s.sources {
		result[name] = source
	}

	return result
}

// RenderTemplate renders a template by name with the given variables
func (s *Set) RenderTemplate(name string, vars map[string]any) (string, error) {
	s.mu.RLock()
	_, exists := s.sources[name]
	if !exists {
		s.mu.RUnlock()
		return "", servicetemplate.ErrTemplateNotFound
	}

	// A source change takes the write lock, so a compile under the read lock
	// never stores a template of a replaced source.
	jetTemplate, err := s.jetSet.GetTemplate(name)
	s.mu.RUnlock()
	if err != nil {
		return "", servicetemplate.NewGetCompiledTemplateError(err)
	}

	// Create a buffer for the output
	var buf bytes.Buffer

	// Create a variables map in the format expected by Jet
	jetVars := make(jet.VarMap)
	for k, v := range vars {
		jetVars.Set(k, v)
	}

	// Render the template
	if err := jetTemplate.Execute(&buf, jetVars, nil); err != nil {
		return "", servicetemplate.NewRenderFailedError(err)
	}

	return buf.String(), nil
}

// RenderPayload renders a template with data from a payload
func (s *Set) RenderPayload(name string, data payload.Payload) (string, error) {
	// Extract data from payload using transcoder
	var vars any
	if err := s.dtt.Unmarshal(data, &vars); err != nil {
		return "", servicetemplate.NewUnmarshalPayloadError(err)
	}

	mvars, ok := vars.(map[string]any)
	if !ok {
		mvars = make(map[string]any)
	}

	// Render the template
	result, err := s.RenderTemplate(name, mvars)
	if err != nil {
		return "", err
	}

	// Return a new payload with the rendered template as a string
	return result, nil
}

// Acquire implements resource.Provider
func (s *Set) Acquire(
	_ context.Context,
	_ registry.ID,
	mode resource.AccessMode,
) (resource.Resource[any], error) {
	// Only support normal mode for now
	if mode != resource.ModeNormal {
		return nil, servicetemplate.NewUnsupportedAccessModeError(string(mode))
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	// Create a template wrapper just for this request
	return &setResource{set: s}, nil
}

// setResource represents a resource wrapper for a template set
type setResource struct {
	set    *Set
	mu     sync.Mutex
	closed bool
}

// Get implements resource.Resource
func (r *setResource) Get() (any, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.closed {
		return nil, resource.ErrReleased
	}

	return r.set, nil
}

// Release implements resource.Resource
func (r *setResource) Release() {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.closed = true
}

// compiledCache holds the compiled templates of one set. A compiled template
// embeds the templates it includes or extends, so any source change drops the
// whole cache.
type compiledCache struct {
	m atomic.Pointer[sync.Map]
}

var _ jet.Cache = (*compiledCache)(nil)

func newCompiledCache() *compiledCache {
	c := &compiledCache{}
	c.m.Store(&sync.Map{})
	return c
}

func (c *compiledCache) Get(path string) *jet.Template {
	if t, ok := c.m.Load().Load(path); ok {
		return t.(*jet.Template)
	}
	return nil
}

func (c *compiledCache) Put(path string, t *jet.Template) {
	c.m.Load().Store(path, t)
}

func (c *compiledCache) reset() {
	c.m.Store(&sync.Map{})
}
