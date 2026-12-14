package agentconnectedapps

import (
	"context"
	"errors"

	"github.com/simplexai-labs/linger/apps/teamhub/internal/composio"
)

// NativeToolkit serves the tools of a toolkit TeamHub runs itself rather than
// through Composio. Its tools are admitted, confirmed and logged exactly like
// Composio's: only the call that reaches the provider differs.
type NativeToolkit interface {
	// Toolkit is the toolkit slug its connections record.
	Toolkit() string
	// Owns reports whether slug is one of its tools.
	Owns(slug string) bool
	GetTool(ctx context.Context, slug, version string) (composio.Tool, error)
	ExecuteTool(ctx context.Context, upstreamID, slug, version string, arguments map[string]any) (composio.ToolExecution, error)
	ConnectionStatus(ctx context.Context, upstreamID string) (composio.ConnectionStatus, error)
}

// WithNativeToolkit routes native's tools and connections to it and every
// other call to provider.
func WithNativeToolkit(provider ToolProvider, native NativeToolkit) ToolProvider {
	return WithNativeToolkits(provider, native)
}

// WithNativeToolkits routes each non-nil native toolkit's owned tools and
// connections to it and delegates every remaining call to provider. Nested
// routed providers are flattened so draft saving and tool routing preserve
// every registered native toolkit regardless of wrapping order.
func WithNativeToolkits(provider ToolProvider, natives ...NativeToolkit) ToolProvider {
	var collected []NativeToolkit
	base := provider
	for {
		existing, ok := base.(routedProvider)
		if !ok {
			break
		}
		collected = append(collected, existing.natives...)
		base = existing.ToolProvider
	}
	for _, native := range natives {
		if native != nil {
			collected = append(collected, native)
		}
	}
	if len(collected) == 0 {
		return base
	}
	return routedProvider{ToolProvider: base, natives: collected}
}

type routedProvider struct {
	ToolProvider
	natives []NativeToolkit
}

// nativeUpstreamOwnership lets a NativeToolkit share a toolkit slug with
// Composio by reporting whether a specific upstream connection belongs to the
// native provider. Toolkits without this interface own all upstreams for their
// toolkit.
type nativeUpstreamOwnership interface {
	OwnsUpstream(ctx context.Context, upstreamID string) (bool, error)
}

// nativeToolSearcher lets a NativeToolkit answer tool discovery queries for
// its owned upstreams directly.
type nativeToolSearcher interface {
	SearchTools(ctx context.Context, req composio.ToolSearchRequest) ([]composio.Tool, error)
}

// upstreamToolProvider resolves a pinned tool for a specific upstream
// connection and reports whether a native toolkit owns that connection,
// keeping native tool schemas and search buckets separate from Composio.
type upstreamToolProvider interface {
	GetToolForUpstream(ctx context.Context, upstreamID, toolkit, slug, version string) (composio.Tool, bool, error)
	OwnsConnection(ctx context.Context, upstreamID, toolkit string) (bool, error)
}

func nativeOwnsUpstream(ctx context.Context, native NativeToolkit, upstreamID string) (bool, error) {
	if ownership, ok := native.(nativeUpstreamOwnership); ok {
		return ownership.OwnsUpstream(ctx, upstreamID)
	}
	return true, nil
}

var (
	errNoFileUpload  = errors.New("the connected app provider stages no files")
	errNoGmailDrafts = errors.New("the connected app provider saves no Gmail drafts")
)

func (p routedProvider) SearchTools(ctx context.Context, req composio.ToolSearchRequest) ([]composio.Tool, error) {
	for _, native := range p.natives {
		if native.Toolkit() != req.ToolkitSlug {
			continue
		}
		owned, err := nativeOwnsUpstream(ctx, native, req.ConnectedAccountID)
		if err != nil {
			return nil, err
		}
		if !owned {
			continue
		}
		if searcher, ok := native.(nativeToolSearcher); ok {
			return searcher.SearchTools(ctx, req)
		}
		break
	}
	if p.ToolProvider == nil {
		return nil, composio.ErrNotConfigured
	}
	return p.ToolProvider.SearchTools(ctx, req)
}

func (p routedProvider) GetToolForUpstream(ctx context.Context, upstreamID, toolkit, slug, version string) (composio.Tool, bool, error) {
	for _, native := range p.natives {
		if native.Toolkit() != toolkit {
			continue
		}
		owned, err := nativeOwnsUpstream(ctx, native, upstreamID)
		if err != nil {
			return composio.Tool{}, true, err
		}
		if owned {
			if !native.Owns(slug) {
				return composio.Tool{}, true, errToolNotFound
			}
			tool, err := native.GetTool(ctx, slug, version)
			return tool, true, err
		}
	}
	return composio.Tool{}, false, nil
}

func (p routedProvider) OwnsConnection(ctx context.Context, upstreamID, toolkit string) (bool, error) {
	for _, native := range p.natives {
		if native.Toolkit() != toolkit {
			continue
		}
		owned, err := nativeOwnsUpstream(ctx, native, upstreamID)
		if err != nil {
			return false, err
		}
		if owned {
			return true, nil
		}
	}
	return false, nil
}

func (p routedProvider) GetTool(ctx context.Context, slug, version string) (composio.Tool, error) {
	for _, native := range p.natives {
		if !native.Owns(slug) {
			continue
		}
		if _, scoped := native.(nativeUpstreamOwnership); !scoped {
			return native.GetTool(ctx, slug, version)
		}
	}
	err := composio.ErrNotConfigured
	if p.ToolProvider != nil {
		var tool composio.Tool
		tool, err = p.ToolProvider.GetTool(ctx, slug, version)
		if err == nil || !errors.Is(err, composio.ErrNotConfigured) {
			return tool, err
		}
	}
	for _, native := range p.natives {
		if native.Owns(slug) {
			return native.GetTool(ctx, slug, version)
		}
	}
	return composio.Tool{}, err
}

func (p routedProvider) ExecuteTool(ctx context.Context, upstreamID, userID, slug, version string, arguments map[string]any) (composio.ToolExecution, error) {
	for _, native := range p.natives {
		ownership, ok := native.(nativeUpstreamOwnership)
		if !ok {
			continue
		}
		owned, err := ownership.OwnsUpstream(ctx, upstreamID)
		if err != nil {
			return composio.ToolExecution{}, err
		}
		if owned {
			if !native.Owns(slug) {
				return composio.ToolExecution{}, errToolNotFound
			}
			return native.ExecuteTool(ctx, upstreamID, slug, version, arguments)
		}
	}
	for _, native := range p.natives {
		if _, scoped := native.(nativeUpstreamOwnership); scoped {
			continue
		}
		if native.Owns(slug) {
			return native.ExecuteTool(ctx, upstreamID, slug, version, arguments)
		}
	}
	if p.ToolProvider == nil {
		return composio.ToolExecution{}, composio.ErrNotConfigured
	}
	return p.ToolProvider.ExecuteTool(ctx, upstreamID, userID, slug, version, arguments)
}

func (p routedProvider) GetConnectionStatusForToolkit(ctx context.Context, upstreamID, toolkit string) (composio.ConnectionStatus, error) {
	for _, native := range p.natives {
		if native.Toolkit() != toolkit {
			continue
		}
		owned, err := nativeOwnsUpstream(ctx, native, upstreamID)
		if err != nil {
			return "", err
		}
		if owned {
			return native.ConnectionStatus(ctx, upstreamID)
		}
	}
	if p.ToolProvider == nil {
		return "", composio.ErrNotConfigured
	}
	return p.ToolProvider.GetConnectionStatusForToolkit(ctx, upstreamID, toolkit)
}

// RequestFileUpload stages files with Composio; native tools take theirs in
// their arguments.
func (p routedProvider) RequestFileUpload(ctx context.Context, request composio.FileUploadRequest) (composio.FileUploadTarget, error) {
	if uploader, ok := p.ToolProvider.(fileUploadProvider); ok {
		return uploader.RequestFileUpload(ctx, request)
	}
	return composio.FileUploadTarget{}, errNoFileUpload
}

// nativeDraftSaver saves a whole message as a draft on a native toolkit's
// connection, for an Agent's canvas draft.
type nativeDraftSaver interface {
	SaveDraftRaw(ctx context.Context, upstreamID, draftID string, raw []byte) (string, error)
}

func (p routedProvider) SaveDraftRaw(ctx context.Context, upstreamID, draftID string, raw []byte) (string, error) {
	for _, native := range p.natives {
		saver, ok := native.(nativeDraftSaver)
		if !ok {
			continue
		}
		owned, err := nativeOwnsUpstream(ctx, native, upstreamID)
		if err != nil {
			return "", err
		}
		if owned {
			return saver.SaveDraftRaw(ctx, upstreamID, draftID, raw)
		}
	}
	if saver, ok := p.ToolProvider.(nativeDraftSaver); ok {
		return saver.SaveDraftRaw(ctx, upstreamID, draftID, raw)
	}
	return "", errNoGmailDrafts
}

func (p routedProvider) SaveGmailDraft(ctx context.Context, connectedAccountID, draftID, raw string) (composio.GmailDraft, error) {
	if drafts, ok := p.ToolProvider.(gmailDraftProvider); ok {
		return drafts.SaveGmailDraft(ctx, connectedAccountID, draftID, raw)
	}
	return composio.GmailDraft{}, errNoGmailDrafts
}

func (p routedProvider) SaveOutlookDraft(ctx context.Context, accountID, draftID string, message composio.OutlookDraftMessage) (composio.GmailDraft, error) {
	if drafts, ok := p.ToolProvider.(outlookDraftProvider); ok {
		return drafts.SaveOutlookDraft(ctx, accountID, draftID, message)
	}
	return composio.GmailDraft{}, errors.New("the connected app provider saves no Outlook drafts")
}
