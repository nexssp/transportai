package ta2a

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"iter"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/a2aproject/a2a-go/v2/a2asrv/taskstore"
	"github.com/nexssp/kernel/xctx"
	"github.com/nexssp/kernel/xerr"
	"github.com/nexssp/transport"
)

const (
	a2aRESTPrefix      = "/a2a/rest"
	a2aJSONRPCPath     = "/a2a/rpc"
	a2aRoleMetadataKey = "nexss.transportai/role"
	a2aSharedIdentity  = "shared-bearer-credential"
)

type A2AIdentityResolver func(context.Context, *http.Request) (string, error)

type a2aIdentityContextKey struct{}

type a2aTaskLink struct {
	internalID string
	updatedAt  time.Time
}

type a2aIdentityInterceptor struct {
	a2asrv.PassthroughCallInterceptor
}

func (a2aIdentityInterceptor) Before(ctx context.Context, callCtx *a2asrv.CallContext, _ *a2asrv.Request) (context.Context, any, error) {
	identity, ok := ctx.Value(a2aIdentityContextKey{}).(string)
	if !ok || identity == "" {
		return ctx, nil, a2a.ErrUnauthenticated
	}
	callCtx.User = a2asrv.NewAuthenticatedUser(identity, nil)
	return ctx, nil, nil
}

// WithA2APublicBaseURL configures the externally visible base URL used in the A2A Agent Card.
// This is needed when the server is behind a reverse proxy or load balancer.
func WithA2APublicBaseURL(baseURL string) Option {
	return func(t *Transport) {
		t.a2aPublicBaseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	}
}

// WithA2AIdentityResolver maps an already-authenticated HTTP request to the A2A task owner.
// If omitted, all requests using the configured bearer credential share one A2A identity.
func WithA2AIdentityResolver(resolve A2AIdentityResolver) Option {
	return func(t *Transport) {
		t.a2aIdentityResolver = resolve
	}
}

// WithA2ATaskStore replaces the SDK's in-memory A2A task store.
func WithA2ATaskStore(store taskstore.Store) Option {
	return func(t *Transport) {
		if store != nil {
			t.a2aRequestOptions = append(t.a2aRequestOptions, a2asrv.WithTaskStore(store))
		}
	}
}

// WithA2ARequestHandlerOptions adds official SDK request-handler options.
func WithA2ARequestHandlerOptions(options ...a2asrv.RequestHandlerOption) Option {
	return func(t *Transport) {
		t.a2aRequestOptions = append(t.a2aRequestOptions, options...)
	}
}

func (t *Transport) setupA2ARoutes() {
	options := append([]a2asrv.RequestHandlerOption(nil), t.a2aRequestOptions...)
	options = append(options, a2asrv.WithCallInterceptors(a2aIdentityInterceptor{}))
	handler := a2asrv.NewHandler(&a2aAgentExecutor{transport: t}, options...)
	restHandler := http.StripPrefix(a2aRESTPrefix, a2asrv.NewRESTHandler(handler))
	jsonRPCHandler := a2asrv.NewJSONRPCHandler(handler)
	t.mux.Handle(a2aRESTPrefix+"/", t.protectA2A(restHandler))
	t.mux.Handle(a2aJSONRPCPath, t.protectA2A(jsonRPCHandler))
}

func (t *Transport) protectA2A(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, scope, release := xctx.NewScope(r.Context())
		defer release()
		scope.Endpoint = r.URL.Path
		scope.RequestID = r.Header.Get(transport.HeaderRequestID)

		ctx, err := t.authenticate(ctx, r)
		if err != nil {
			writeError(w, r, err)
			return
		}

		identity := a2aSharedIdentity
		if t.a2aIdentityResolver != nil {
			identity, err = t.a2aIdentityResolver(ctx, r)
			if err != nil {
				writeError(w, r, err)
				return
			}
			identity = strings.TrimSpace(identity)
			if identity == "" {
				writeError(w, r, xerr.Unauthorized("A2A identity resolver returned an empty identity"))
				return
			}
		}

		ctx = context.WithValue(ctx, a2aIdentityContextKey{}, identity)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (t *Transport) loadAgentCard(ctx context.Context) (AgentCard, error) {
	var card AgentCard
	var err error
	switch {
	case t.cardProvider != nil:
		card, err = t.cardProvider.AgentCard(ctx)
	case t.agent != nil:
		card, err = t.agent.Card(ctx)
	default:
		card, err = t.Card(ctx)
	}
	if err != nil {
		return AgentCard{}, err
	}
	if len(card.Roles) == 0 {
		card.Roles = t.roleHelp()
	}
	return card, nil
}

func (t *Transport) resolveA2APublicBaseURL(r *http.Request, card AgentCard) (string, error) {
	base := t.a2aPublicBaseURL
	if base == "" {
		base = card.URL
	}
	if base == "" {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		if r.Host == "" {
			return "", xerr.Internal("A2A public URL is unavailable; configure WithA2APublicBaseURL")
		}
		base = scheme + "://" + r.Host
	}

	parsed, err := url.Parse(base)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", xerr.Internal("invalid A2A public base URL; configure an absolute HTTP(S) URL")
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	return strings.TrimRight(parsed.String(), "/"), nil
}

func (t *Transport) modernAgentCard(card AgentCard, baseURL string) *a2a.AgentCard {
	name := card.Name
	if name == "" {
		name = "nexss-a2a-agent"
	}
	version := card.Version
	if version == "" {
		version = "1.0.0"
	}
	description := card.Description
	if description == "" {
		description = "A2A agent"
	}
	inputModes := a2aMIMEModes(card.DefaultInputModes)
	if len(inputModes) == 0 {
		inputModes = []string{"text/plain", "application/json"}
	}
	outputModes := a2aMIMEModes(card.DefaultOutputModes)
	if len(outputModes) == 0 {
		outputModes = []string{"text/plain", "application/json"}
	}

	return &a2a.AgentCard{
		SupportedInterfaces: []*a2a.AgentInterface{
			a2a.NewAgentInterface(baseURL+a2aRESTPrefix, a2a.TransportProtocolHTTPJSON),
			a2a.NewAgentInterface(baseURL+a2aJSONRPCPath, a2a.TransportProtocolJSONRPC),
		},
		Capabilities: a2a.AgentCapabilities{
			Streaming:         true,
			PushNotifications: false,
		},
		DefaultInputModes:  inputModes,
		DefaultOutputModes: outputModes,
		Description:        description,
		Name:               name,
		SecurityRequirements: a2a.SecurityRequirementsOptions{
			{a2a.SecuritySchemeName("bearerAuth"): a2a.SecuritySchemeScopes{}},
		},
		SecuritySchemes: a2a.NamedSecuritySchemes{
			a2a.SecuritySchemeName("bearerAuth"): a2a.HTTPAuthSecurityScheme{Scheme: "Bearer"},
		},
		Skills:  a2aSkills(card, inputModes, outputModes),
		Version: version,
	}
}

type hybridAgentCard struct {
	*a2a.AgentCard
	URL          string              `json:"url,omitempty"`
	Roles        map[string]RoleHelp `json:"roles,omitempty"`
	Capabilities map[string]bool     `json:"capabilities"`
}

func (t *Transport) agentCardResponse(r *http.Request, card AgentCard) (hybridAgentCard, error) {
	baseURL, err := t.resolveA2APublicBaseURL(r, card)
	if err != nil {
		return hybridAgentCard{}, err
	}
	legacyURL := card.URL
	if legacyURL == "" {
		legacyURL = baseURL
	}
	capabilities := make(map[string]bool, len(card.Capabilities)+3)
	maps.Copy(capabilities, card.Capabilities)
	capabilities["streaming"] = true
	capabilities["pushNotifications"] = false
	capabilities["extendedAgentCard"] = false
	return hybridAgentCard{
		AgentCard:    t.modernAgentCard(card, baseURL),
		URL:          legacyURL,
		Roles:        card.Roles,
		Capabilities: capabilities,
	}, nil
}

func a2aSkills(card AgentCard, inputModes, outputModes []string) []a2a.AgentSkill {
	roles := make([]string, 0, len(card.Roles))
	for role := range card.Roles {
		roles = append(roles, role)
	}
	sort.Strings(roles)
	skills := make([]a2a.AgentSkill, 0, len(card.Skills)+len(roles))
	seen := make(map[string]struct{}, len(card.Skills)+len(roles))
	for _, role := range roles {
		help := card.Roles[role]
		description := help.Description
		if description == "" {
			description = role
		}
		skills = append(skills, a2a.AgentSkill{
			Description: description,
			Examples:    append([]string(nil), help.Examples...),
			ID:          role,
			InputModes:  append([]string(nil), inputModes...),
			Name:        role,
			OutputModes: append([]string(nil), outputModes...),
			Tags:        []string{role},
		})
		seen[role] = struct{}{}
	}
	for i, name := range card.Skills {
		if _, ok := seen[name]; ok {
			continue
		}
		skills = append(skills, a2a.AgentSkill{
			Description: name,
			ID:          fmt.Sprintf("skill-%d", i+1),
			InputModes:  append([]string(nil), inputModes...),
			Name:        name,
			OutputModes: append([]string(nil), outputModes...),
			Tags:        []string{name},
		})
	}
	return skills
}

func a2aMIMEModes(modes []string) []string {
	if len(modes) == 0 {
		return nil
	}
	out := make([]string, 0, len(modes))
	for _, mode := range modes {
		switch mode {
		case "text":
			out = append(out, "text/plain")
		case "data":
			out = append(out, "application/json")
		case "file":
			out = append(out, "application/octet-stream")
		default:
			out = append(out, mode)
		}
	}
	return out
}

type a2aAgentExecutor struct {
	transport *Transport
}

type a2aStreamState struct {
	mu            sync.Mutex
	artifactIDs   map[string]a2a.ArtifactID
	streamedNames map[string]struct{}
	textStreamed  bool
}

func newA2AStreamState() *a2aStreamState {
	return &a2aStreamState{
		artifactIDs:   make(map[string]a2a.ArtifactID),
		streamedNames: make(map[string]struct{}),
	}
}

func (s *a2aStreamState) withHandlers(ctx context.Context, execCtx *a2asrv.ExecutorContext, cancel context.CancelFunc, yield func(a2a.Event, error) bool) context.Context {
	ctx = WithStreamYield(ctx, func(chunk string) error {
		return s.yieldText(execCtx, cancel, yield, chunk)
	})
	return WithStreamArtifactYield(ctx, func(artifact Artifact) error {
		return s.yieldArtifact(execCtx, cancel, yield, artifact)
	})
}

func (s *a2aStreamState) yieldText(execCtx *a2asrv.ExecutorContext, cancel context.CancelFunc, yield func(a2a.Event, error) bool, chunk string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	const key = "\x00text-response"
	var event *a2a.TaskArtifactUpdateEvent
	if artifactID, ok := s.artifactIDs[key]; ok {
		event = a2a.NewArtifactUpdateEvent(execCtx, artifactID, a2a.NewTextPart(chunk))
	} else {
		event = a2a.NewArtifactEvent(execCtx, a2a.NewTextPart(chunk))
		event.Artifact.Name = "response"
		s.artifactIDs[key] = event.Artifact.ID
	}
	s.textStreamed = true
	if !yield(event, nil) {
		cancel()
		return context.Canceled
	}
	return nil
}

func (s *a2aStreamState) yieldArtifact(execCtx *a2asrv.ExecutorContext, cancel context.CancelFunc, yield func(a2a.Event, error) bool, artifact Artifact) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	key := artifact.Name
	if key == "" {
		key = fmt.Sprintf("streamed-artifact-%d", len(s.streamedNames)+1)
	}
	s.streamedNames[artifact.Name] = struct{}{}
	parts := a2aPartsFromArtifact(artifact)
	if len(parts) == 0 {
		return nil
	}
	var event *a2a.TaskArtifactUpdateEvent
	if artifactID, ok := s.artifactIDs[key]; ok {
		event = a2a.NewArtifactUpdateEvent(execCtx, artifactID, parts...)
	} else {
		event = a2a.NewArtifactEvent(execCtx, parts...)
		event.Artifact.Name = artifact.Name
		event.Artifact.Description = artifact.Type
		s.artifactIDs[key] = event.Artifact.ID
	}
	if !yield(event, nil) {
		cancel()
		return context.Canceled
	}
	return nil
}

func (s *a2aStreamState) hasArtifact(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.streamedNames[name]
	return ok
}

func (s *a2aStreamState) hasText() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.textStreamed
}

func (e *a2aAgentExecutor) Execute(ctx context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		if execCtx == nil || execCtx.Message == nil {
			yield(nil, a2a.ErrInvalidParams)
			return
		}
		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		if execCtx.StoredTask == nil && !yield(a2a.NewSubmittedTask(execCtx, execCtx.Message), nil) {
			return
		}
		if !yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateWorking, nil), nil) {
			return
		}

		msg, err := e.messageFromExecution(execCtx)
		if err != nil {
			yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateFailed, a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart(err.Error()))), nil)
			return
		}

		streamState := newA2AStreamState()
		streamCtx := streamState.withHandlers(runCtx, execCtx, cancel, yield)
		task, sendErr := e.transport.agent.Send(streamCtx, msg)
		if task.ID != "" {
			e.transport.rememberA2ATask(string(execCtx.TaskID), task)
		}
		if task.ID == "" {
			if sendErr == nil {
				sendErr = errors.New("agent returned a task without an ID")
			}
			yield(nil, sendErr)
			return
		}
		e.emitFinalTaskEvents(ctx, runCtx, execCtx, task, sendErr, streamState, yield)
	}
}

func (e *a2aAgentExecutor) messageFromExecution(execCtx *a2asrv.ExecutorContext) (Message, error) {
	role, err := e.resolveRole(execCtx)
	if err != nil {
		return Message{}, err
	}
	identity := a2aSharedIdentity
	if execCtx.User != nil && execCtx.User.Name != "" {
		identity = execCtx.User.Name
	}
	internalContextID := scopedA2AContextID(identity, execCtx.ContextID, execCtx.TaskID)
	msg, err := customMessageFromA2A(execCtx.Message, role, internalContextID)
	if err != nil {
		return Message{}, err
	}
	msg.SetMetadataString(a2aRoleMetadataKey, role)
	msg.SetMetadataString(metaTaskID, string(execCtx.TaskID))
	return msg, nil
}

func (e *a2aAgentExecutor) emitFinalTaskEvents(ctx, runCtx context.Context, execCtx *a2asrv.ExecutorContext, task Task, sendErr error, streamState *a2aStreamState, yield func(a2a.Event, error) bool) {
	if runCtx.Err() != nil || ctx.Err() != nil {
		task.Status = TaskStatusCanceled
		task.Text = ""
		task.Artifacts = nil
		task.Error = nil
	} else if sendErr != nil && task.Status == "" {
		task.Status = TaskStatusFailed
		task.Text = sendErr.Error()
	}

	for _, artifact := range task.Artifacts {
		if streamState.hasArtifact(artifact.Name) {
			continue
		}
		parts := a2aPartsFromArtifact(artifact)
		if len(parts) == 0 {
			continue
		}
		event := a2a.NewArtifactEvent(execCtx, parts...)
		event.Artifact.Name = artifact.Name
		event.Artifact.Description = artifact.Type
		if !yield(event, nil) {
			return
		}
	}

	var statusMessage *a2a.Message
	if task.Text != "" && !streamState.hasText() {
		statusMessage = a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart(task.Text))
	}
	yield(a2a.NewStatusUpdateEvent(execCtx, a2aTaskState(task.Status), statusMessage), nil)
}

func (e *a2aAgentExecutor) Cancel(ctx context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		if execCtx == nil {
			yield(nil, a2a.ErrInvalidParams)
			return
		}
		internalID := e.transport.a2aInternalTaskID(string(execCtx.TaskID))
		if internalID == "" {
			internalID = string(execCtx.TaskID)
		}
		if internalID != "" {
			if err := e.transport.agent.Cancel(ctx, internalID); err != nil {
				e.transport.logger.WarnContext(ctx, "a2a_internal_cancel_failed", "task_id", internalID, "error", err)
			}
		}
		yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCanceled, nil), nil)
	}
}

func (e *a2aAgentExecutor) resolveRole(execCtx *a2asrv.ExecutorContext) (string, error) {
	if role := metadataRole(execCtx.Message.Metadata); role != "" {
		return role, nil
	}
	if role := metadataRole(execCtx.Metadata); role != "" {
		return role, nil
	}
	if execCtx.StoredTask != nil {
		for _, v := range slices.Backward(execCtx.StoredTask.History) {
			if role := metadataRole(v.Metadata); role != "" {
				return role, nil
			}
		}
	}
	if _, ok := e.transport.agent.(*Transport); ok {
		e.transport.mu.RLock()
		defer e.transport.mu.RUnlock()
		if len(e.transport.bindings) == 1 {
			for role := range e.transport.bindings {
				return role, nil
			}
		}
	}
	return "", xerr.BadRequest("A2A message metadata must include the Nexss role in " + a2aRoleMetadataKey)
}

func metadataRole(metadata map[string]any) string {
	if role, ok := metadata[a2aRoleMetadataKey].(string); ok {
		return strings.TrimSpace(role)
	}
	return ""
}

func customMessageFromA2A(message *a2a.Message, role, contextID string) (Message, error) {
	converted := Message{
		Role:      role,
		ContextID: contextID,
		Metadata:  cloneA2AMetadata(message.Metadata),
	}
	for _, part := range message.Parts {
		if part == nil {
			continue
		}
		switch content := part.Content.(type) {
		case a2a.Text:
			converted.Parts = append(converted.Parts, Part{Type: PartText, Text: string(content)})
		case a2a.Raw:
			converted.Parts = append(converted.Parts, Part{Type: PartFile, File: &FilePart{Name: part.Filename, MimeType: part.MediaType, Content: append([]byte(nil), content...)}})
		case a2a.URL:
			converted.Parts = append(converted.Parts, Part{Type: PartFile, File: &FilePart{Name: part.Filename, MimeType: part.MediaType, URL: string(content)}})
		case a2a.Data:
			data, ok := content.Value.(map[string]any)
			if !ok {
				data = map[string]any{"value": content.Value}
			}
			converted.Parts = append(converted.Parts, Part{Type: PartData, Data: data})
		default:
			return Message{}, xerr.BadRequest(fmt.Sprintf("unsupported A2A part content %T", content))
		}
	}
	if len(converted.Parts) == 0 {
		return Message{}, xerr.BadRequest("A2A message must include at least one supported part")
	}
	converted.Text = normalizeMessageText(converted)
	if err := converted.Validate(); err != nil {
		return Message{}, err
	}
	return converted, nil
}

func cloneA2AMetadata(metadata map[string]any) map[string]any {
	if len(metadata) == 0 {
		return nil
	}
	cloned := make(map[string]any, len(metadata))
	maps.Copy(cloned, metadata)
	return cloned
}

func a2aPartsFromArtifact(artifact Artifact) []*a2a.Part {
	if artifact.URL != "" {
		return []*a2a.Part{a2a.NewFileURLPart(a2a.URL(artifact.URL), artifact.MimeType)}
	}
	if artifact.Data == nil {
		return nil
	}
	if text, ok := artifact.Data.(string); ok && (artifact.Type == string(PartText) || artifact.MimeType == "text/plain") {
		return []*a2a.Part{a2a.NewTextPart(text)}
	}
	if raw, ok := artifact.Data.([]byte); ok {
		part := a2a.NewRawPart(append([]byte(nil), raw...))
		part.Filename = artifact.Name
		part.MediaType = artifact.MimeType
		return []*a2a.Part{part}
	}
	return []*a2a.Part{a2a.NewDataPart(artifact.Data)}
}

func a2aTaskState(status TaskStatus) a2a.TaskState {
	switch status {
	case TaskStatusSubmitted:
		return a2a.TaskStateSubmitted
	case TaskStatusWorking:
		return a2a.TaskStateWorking
	case TaskStatusInputRequired:
		return a2a.TaskStateInputRequired
	case TaskStatusCompleted:
		return a2a.TaskStateCompleted
	case TaskStatusCanceled:
		return a2a.TaskStateCanceled
	case TaskStatusRejected:
		return a2a.TaskStateRejected
	case TaskStatusFailed:
		return a2a.TaskStateFailed
	default:
		return a2a.TaskStateFailed
	}
}

func scopedA2AContextID(identity, contextID string, taskID a2a.TaskID) string {
	if contextID == "" {
		contextID = string(taskID)
	}
	digest := sha256.Sum256([]byte(identity))
	return "a2a:" + hex.EncodeToString(digest[:]) + ":" + contextID
}

func (t *Transport) rememberA2ATask(externalID string, task Task) {
	if externalID == "" || task.ID == "" {
		return
	}
	if task.Status == TaskStatusCompleted || task.Status == TaskStatusFailed || task.Status == TaskStatusRejected || task.Status == TaskStatusCanceled {
		t.a2aTaskIDsMu.Lock()
		delete(t.a2aTaskIDs, externalID)
		t.a2aTaskIDsMu.Unlock()
		return
	}
	t.a2aTaskIDsMu.Lock()
	t.a2aTaskIDs[externalID] = a2aTaskLink{internalID: task.ID, updatedAt: time.Now().UTC()}
	t.a2aTaskIDsMu.Unlock()
}

func (t *Transport) a2aInternalTaskID(externalID string) string {
	t.a2aTaskIDsMu.RLock()
	link := t.a2aTaskIDs[externalID]
	t.a2aTaskIDsMu.RUnlock()
	return link.internalID
}

func (t *Transport) sweepExpiredA2ATaskIDs(now time.Time) {
	if t.taskTTL <= 0 {
		return
	}
	t.a2aTaskIDsMu.Lock()
	for id, link := range t.a2aTaskIDs {
		if now.Sub(link.updatedAt) > t.taskTTL {
			delete(t.a2aTaskIDs, id)
		}
	}
	t.a2aTaskIDsMu.Unlock()
}
