package assistant

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	domourmodel "github.com/qtopie/domour/ark/cognitor"
	"github.com/qtopie/domour/ark/schema"
	"github.com/qtopie/domour/ark/session"
	"github.com/qtopie/domour/ark/spi/security"
	"github.com/qtopie/domour/ark/spi/capability"
	"github.com/qtopie/domour/ark/spi/cognition"
	infraspi "github.com/qtopie/domour/ark/spi/infra"
	runtimespi "github.com/qtopie/domour/ark/spi/runtime"
	"github.com/qtopie/domour/internal/app/assistant/shared"
	bioniccontext "github.com/qtopie/domour/internal/bionic/context"
	"github.com/qtopie/domour/internal/bionic/tool"
	"github.com/qtopie/domour/internal/brain"
	"github.com/qtopie/domour/internal/cognitor/proxy"
	appconfig "github.com/qtopie/domour/internal/config"
	"github.com/qtopie/domour/internal/engine"
	"github.com/qtopie/domour/internal/infra/eventbus"
	providerruntime "github.com/qtopie/domour/internal/infra/llm/runtime"
)

type AssistantService struct {
	engine            engine.Engine
	store             session.Store
	locker            session.Locker
	interceptor       bioniccontext.ChatContextInterceptor
	eb                eventbus.EventBus
	orchestrator      engine.AgentOrchestrator
	orchWrapper       func(engine.AgentOrchestrator) engine.AgentOrchestrator
	orchWrapped       bool
	router            runtimespi.Router
	executionPolicies map[cognition.ExecutionMode]cognition.ModeExecutionPolicy
	preTurnHooks      []runtimespi.PreTurnHook
	deepMemoryStore   cognition.DeepMemoryStore
	sleepConsolidator *brain.SleepConsolidator
	taskManager       capability.TaskManager
	questionAsker     capability.QuestionAsker
	stepHandler       capability.StepHandler
	scheduler         capability.Scheduler
	scheduleHandler   capability.ScheduleTriggerHandler
	sandboxPolicy     *capability.SandboxPolicy
	securityGate      security.SecurityGate
	compressInFlight  sync.Map
}

type AssistantServiceOption func(*AssistantService)

func WithServiceOrchestrator(orch engine.AgentOrchestrator) AssistantServiceOption {
	return func(s *AssistantService) {
		if orch != nil {
			s.orchestrator = orch
			s.orchWrapped = false
		}
	}
}

// WithServiceOrchestratorWrapper wraps the service's default LocalOrchestrator
// after cognition policies and episode recorders are bound.
func WithServiceOrchestratorWrapper(fn func(engine.AgentOrchestrator) engine.AgentOrchestrator) AssistantServiceOption {
	return func(s *AssistantService) {
		if fn != nil {
			s.orchWrapper = fn
		}
	}
}

func WithServiceEventBus(eb eventbus.EventBus) AssistantServiceOption {
	return func(s *AssistantService) {
		if eb != nil {
			s.eb = eb
		}
	}
}

func WithServiceRouter(r runtimespi.Router) AssistantServiceOption {
	return func(s *AssistantService) {
		if r != nil {
			s.router = r
		}
	}
}

func WithServiceExecutionPolicies(policies map[cognition.ExecutionMode]cognition.ModeExecutionPolicy) AssistantServiceOption {
	return func(s *AssistantService) {
		if len(policies) > 0 {
			s.executionPolicies = policies
		}
	}
}

func WithServiceDeepMemoryStore(mem cognition.DeepMemoryStore) AssistantServiceOption {
	return func(s *AssistantService) {
		if mem != nil {
			s.deepMemoryStore = mem
		}
	}
}

func WithServicePreTurnHook(h runtimespi.PreTurnHook) AssistantServiceOption {
	return func(s *AssistantService) {
		if h != nil {
			s.preTurnHooks = append(s.preTurnHooks, h)
		}
	}
}

func WithServiceSleepConsolidator(sc *brain.SleepConsolidator) AssistantServiceOption {
	return func(s *AssistantService) {
		if sc != nil {
			s.sleepConsolidator = sc
		}
	}
}

func WithServiceTaskManager(tm capability.TaskManager) AssistantServiceOption {
	return func(s *AssistantService) {
		if tm != nil {
			s.taskManager = tm
		}
	}
}

func WithServiceQuestionAsker(qa capability.QuestionAsker) AssistantServiceOption {
	return func(s *AssistantService) {
		if qa != nil {
			s.questionAsker = qa
		}
	}
}

func WithServiceStepHandler(fn capability.StepHandler) AssistantServiceOption {
	return func(s *AssistantService) {
		if fn != nil {
			s.stepHandler = fn
		}
	}
}

func WithServiceScheduler(sched capability.Scheduler) AssistantServiceOption {
	return func(s *AssistantService) {
		if sched != nil {
			s.scheduler = sched
		}
	}
}

func WithServiceScheduleTriggerHandler(fn capability.ScheduleTriggerHandler) AssistantServiceOption {
	return func(s *AssistantService) {
		if fn != nil {
			s.scheduleHandler = fn
		}
	}
}

func WithServiceSandboxPolicy(policy capability.SandboxPolicy) AssistantServiceOption {
	return func(s *AssistantService) {
		p := policy
		s.sandboxPolicy = &p
	}
}

func WithServiceSecurityGate(gate security.SecurityGate) AssistantServiceOption {
	return func(s *AssistantService) {
		if gate != nil {
			s.securityGate = gate
		}
	}
}

func NewAssistantService(
	eng engine.Engine,
	store session.Store,
	opts ...AssistantServiceOption,
) *AssistantService {
	var eb eventbus.EventBus
	var orch engine.AgentOrchestrator
	if eng != nil {
		eb = eng.EventBus()
		orch = eng.Orchestrator()
	}
	s := &AssistantService{
		engine:       eng,
		store:        store,
		locker:       session.NewLocalLocker(),
		interceptor:  bioniccontext.NewChatContextInterceptor(),
		eb:           eb,
		orchestrator: orch,
		router:       runtimespi.NewDefaultDualPathwayRouter(),
	}
	for _, opt := range opts {
		opt(s)
	}
	if s.eb != nil && eng != nil && s.orchestrator == eng.Orchestrator() && s.eb != eng.EventBus() {
		s.orchestrator = engine.NewLocalOrchestrator(eng.Cognitor(), eng.Executor(), s.eb)
	}
	s.bindOrchestratorCognition()
	s.bindToolManagerExtensions()
	s.applyOrchestratorWrapper()
	return s
}

func (s *AssistantService) bindToolManagerExtensions() {
	if s.engine == nil || s.engine.Executor() == nil {
		return
	}
	tm := s.engine.Executor().ToolManager()
	if tm == nil {
		return
	}
	if s.taskManager != nil {
		tm.SetTaskManager(s.taskManager)
	}
	if s.questionAsker != nil {
		tm.SetQuestionAsker(s.questionAsker)
	}
	if s.stepHandler != nil {
		tm.SetStepHandler(s.stepHandler)
	}
	if s.scheduler != nil {
		tm.SetScheduler(s.scheduler)
	}
	if s.sandboxPolicy != nil {
		tm.SetSandboxPolicy(*s.sandboxPolicy)
	}
	if s.securityGate != nil {
		tm.SetSecurityGate(s.securityGate)
	}
	if ls, ok := tm.Scheduler().(*tool.LocalScheduler); ok && ls != nil {
		if s.scheduleHandler != nil {
			ls.SetTriggerHandler(s.scheduleHandler)
		} else if s.eb != nil && !ls.HasTriggerHandler() {
			eb := s.eb
			ls.SetTriggerHandler(func(ev capability.ScheduleEvent) {
				if payload, err := json.Marshal(ev); err == nil {
					_ = eb.Publish(context.Background(), "agent/schedule/triggered", payload)
				}
			})
		}
	}
}

func (s *AssistantService) applyOrchestratorWrapper() {
	if s.orchWrapper == nil || s.orchestrator == nil || s.orchWrapped {
		return
	}
	if wrapped := s.orchWrapper(s.orchestrator); wrapped != nil {
		s.orchestrator = wrapped
		s.orchWrapped = true
	}
}

func (s *AssistantService) bindOrchestratorCognition() {
	lo, ok := s.orchestrator.(*engine.LocalOrchestrator)
	if !ok || lo == nil {
		return
	}
	if len(s.executionPolicies) > 0 {
		lo.SetExecutionPolicies(s.executionPolicies)
	}
	if s.deepMemoryStore != nil {
		mem := s.deepMemoryStore
		lo.SetEpisodeRecorder(func(ctx context.Context, ep cognition.Episode) {
			_ = mem.SaveEpisode(ctx, ep)
		})
	}
}

func (s *AssistantService) resolveWorkflowTimeout(stage string) time.Duration {
	cfg, _ := appconfig.LoadDomourConfig()
	return engine.ResolveModeExecutionPolicy(stage, nil, cfg.ExecutionPolicies, s.executionPolicies, 0).WorkflowTimeout
}

func (s *AssistantService) waitForWorkflowStream(ctx context.Context, workflowID, stage string, doneChan <-chan struct{}) error {
	wfTimeout := s.resolveWorkflowTimeout(stage)
	var timeoutCh <-chan time.Time
	if wfTimeout > 0 {
		t := time.NewTimer(wfTimeout)
		defer t.Stop()
		timeoutCh = t.C
	}
	cancelWF := func() {
		if co, ok := s.orchestrator.(infraspi.CancellableOrchestrator); ok {
			_ = co.CancelWorkflow(workflowID)
		}
	}
	select {
	case <-doneChan:
		return nil
	case <-ctx.Done():
		cancelWF()
		return ctx.Err()
	case <-timeoutCh:
		cancelWF()
		return fmt.Errorf("agent workflow %s timed out waiting for stream completion after %s", workflowID, wfTimeout)
	}
}

func (s *AssistantService) applyPreTurnHooks(ctx context.Context, sessionID, userQuery string) string {
	if s.sleepConsolidator != nil {
		s.sleepConsolidator.TouchActivity()
	}
	if len(s.preTurnHooks) == 0 || strings.TrimSpace(userQuery) == "" {
		return ""
	}
	tc := &runtimespi.TurnContext{
		SessionID: sessionID,
		UserQuery: userQuery,
		Meta:      make(map[string]string),
	}
	for _, h := range s.preTurnHooks {
		_ = h.BeforeTurn(ctx, tc)
	}
	return strings.TrimSpace(tc.Meta["recalled_memory"])
}

// Reflect implements brain.BrainReflector for bounded cognitive introspection & sleep consolidation.
func (s *AssistantService) Reflect(ctx context.Context, _ string, prompt string) (string, error) {
	if s.engine == nil || s.engine.Cognitor() == nil {
		return "", fmt.Errorf("cognitor unavailable")
	}
	client, err := s.engine.Cognitor().GetClient(ctx, "chat")
	if err != nil {
		return "", err
	}
	resp, err := client.GenerateText(ctx, []*schema.Message{
		schema.SystemMessage(prompt),
	})
	if err != nil {
		return "", err
	}
	return resp.Content, nil
}

func (s *AssistantService) Router() runtimespi.Router {
	return s.router
}

func (s *AssistantService) Store() session.Store {
	return s.store
}

func (s *AssistantService) EventBus() eventbus.EventBus {
	return s.eb
}

func (s *AssistantService) Orchestrator() engine.AgentOrchestrator {
	return s.orchestrator
}

func (s *AssistantService) Engine() engine.Engine {
	return s.engine
}

func (s *AssistantService) Locker() session.Locker {
	return s.locker
}

func (s *AssistantService) GetSession(ctx context.Context, sessionID string) (session.Session, error) {
	if s.store == nil {
		return session.Session{
			ID:        sessionID,
			CreatedAt: time.Now(),
			UpdatedAt: time.Now(),
		}, nil
	}

	sess, err := s.store.GetSession(ctx, sessionID)
	if err == nil && (len(sess.History) > 0 || strings.TrimSpace(sess.Workspace) != "") {
		return sess, nil
	}

	// Try to lazy-load from the unified query service (which scans local CLI logs)
	infos, queryErr := session.QuerySessions(ctx, s.store, session.QueryFilter{SessionID: sessionID})
	if queryErr == nil && len(infos) > 0 {
		info := infos[0]
		loadedSess := session.Session{
			ID:             info.SessionID,
			Workspace:      sess.Workspace,
			ActiveProvider: info.Provider,
			ActiveModel:    info.Model,
			History:        info.History,
			CreatedAt:      info.UpdatedAt,
			UpdatedAt:      info.UpdatedAt,
		}
		_ = s.store.SaveSession(ctx, loadedSess)
		return loadedSess, nil
	}

	return sess, nil
}

func (s *AssistantService) AppendHistory(ctx context.Context, sessionID, role, content string) error {
	return s.AppendHistoryWithMeta(ctx, sessionID, role, content, "", "")
}

func (s *AssistantService) AppendHistoryWithMeta(ctx context.Context, sessionID, role, content, provider, model string) error {
	return s.AppendHistoryWithSticky(ctx, sessionID, role, content, provider, model, true)
}

// AppendHistoryWithSticky appends a message to session history and updates ActiveProvider/ActiveModel
// only when updateSticky is true, preventing temporary dual-pathway splits from polluting session stickiness.
func (s *AssistantService) AppendHistoryWithSticky(ctx context.Context, sessionID, role, content, provider, model string, updateSticky bool) error {
	return s.AppendHistoryWithSensitivity(ctx, sessionID, role, content, provider, model, updateSticky, "")
}

func (s *AssistantService) AppendHistoryWithSensitivity(ctx context.Context, sessionID, role, content, provider, model string, updateSticky bool, sensitivity string) error {
	if s.store == nil {
		return nil
	}

	sess, err := s.GetSession(ctx, sessionID)
	if err != nil {
		return err
	}

	var maxSeq int32 = 0
	for _, m := range sess.History {
		if m.Seq > maxSeq {
			maxSeq = m.Seq
		}
	}
	if sess.CompressedSeqMax > maxSeq {
		maxSeq = sess.CompressedSeqMax
	}
	newSeq := maxSeq + 1

	msg := shared.Message{
		Role:        role,
		Content:     content,
		Time:        time.Now().Unix(),
		Seq:         newSeq,
		Provider:    provider,
		Model:       model,
		Sensitivity: strings.TrimSpace(sensitivity),
	}

	sess.History = append(sess.History, msg)

	if updateSticky {
		if provider != "" {
			sess.ActiveProvider = provider
		}
		if model != "" {
			sess.ActiveModel = model
		}
	}

	if provider != "" {
		if sess.ProviderStats == nil {
			sess.ProviderStats = make(map[string]*session.ProviderStat)
		}
		stat, ok := sess.ProviderStats[provider]
		if !ok {
			stat = &session.ProviderStat{}
			sess.ProviderStats[provider] = stat
		}
		stat.CallCount++
		stat.TokenUsed += int64(EstimateTokenCount(content))
	}

	cfg, _ := appconfig.LoadDomourConfig()
	activeProvider := sess.ActiveProvider
	if activeProvider == "" {
		activeProvider = cfg.DefaultProviderName()
	}
	activeModel := sess.ActiveModel
	if activeModel == "" {
		activeModel = cfg.DefaultModelName()
	}

	_, compressTrigger := GetModelThresholds(cfg, activeProvider, activeModel)

	totalTokens := EstimateTokenCount(sess.MemorySummary)
	for _, m := range sess.History {
		totalTokens += EstimateTokenCount(m.Content)
	}

	if err := s.store.SaveSession(ctx, sess); err != nil {
		return err
	}

	if totalTokens > compressTrigger {
		if _, loaded := s.compressInFlight.LoadOrStore(sessionID, struct{}{}); !loaded {
			bgCtx := context.WithoutCancel(ctx)
			go func(sid string) {
				defer s.compressInFlight.Delete(sid)
				cCtx, cancel := context.WithTimeout(bgCtx, 30*time.Second)
				defer cancel()
				unlock, lockErr := s.Locker().Lock(cCtx, sid)
				if lockErr != nil {
					return
				}
				defer unlock()
				latestSess, getErr := s.GetSession(cCtx, sid)
				if getErr != nil {
					return
				}
				if compErr := s.compressSessionIfNeeded(cCtx, &latestSess); compErr == nil {
					_ = s.store.SaveSession(cCtx, latestSess)
				}
			}(sessionID)
		}
	}

	return nil
}

// RebindOptions dynamically updates the service's store and optional SPI components.
// Used when the host registers gRPC services during Provision and injects cluster-aware
// store/eventbus/router/orchestrator during Start.
func (s *AssistantService) RebindOptions(store session.Store, opts ...AssistantServiceOption) {
	if store != nil {
		s.store = store
	}
	for _, opt := range opts {
		opt(s)
	}
	if s.eb != nil && s.engine != nil {
		if s.orchestrator == nil || s.orchestrator == s.engine.Orchestrator() {
			s.orchestrator = engine.NewLocalOrchestrator(s.engine.Cognitor(), s.engine.Executor(), s.eb)
		} else if lo, ok := s.orchestrator.(*engine.LocalOrchestrator); ok && lo.EventBus() != s.eb {
			s.orchestrator = engine.NewLocalOrchestrator(s.engine.Cognitor(), s.engine.Executor(), s.eb)
		}
	}
	s.bindOrchestratorCognition()
	s.bindToolManagerExtensions()
	s.applyOrchestratorWrapper()
}

// GetSessionWorkspace returns the workspace directory persisted for the session.
func (s *AssistantService) GetSessionWorkspace(ctx context.Context, sessionID string) (string, error) {
	sess, err := s.GetSession(ctx, sessionID)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(sess.Workspace), nil
}

// SetSessionWorkspace updates and persists the workspace directory bound to the session.
func (s *AssistantService) SetSessionWorkspace(ctx context.Context, sessionID, workspace string) error {
	trimmed := strings.TrimSpace(workspace)
	sess, err := s.GetSession(ctx, sessionID)
	if err != nil {
		return err
	}
	if sess.ID == "" {
		sess.ID = sessionID
	}
	if sess.CreatedAt.IsZero() {
		sess.CreatedAt = time.Now()
	}
	if strings.TrimSpace(sess.Workspace) == trimmed {
		return nil
	}
	sess.Workspace = trimmed
	sess.UpdatedAt = time.Now()
	if s.store == nil {
		return nil
	}
	return s.store.SaveSession(ctx, sess)
}

func (s *AssistantService) resolveSessionWorkspace(ctx context.Context, sessionID string, sess *session.Session, reqWorkspace string) string {
	trimmed := strings.TrimSpace(reqWorkspace)
	if trimmed != "" {
		if sess != nil && strings.TrimSpace(sess.Workspace) != trimmed {
			sess.Workspace = trimmed
			sess.UpdatedAt = time.Now()
			if sess.ID == "" {
				sess.ID = sessionID
			}
			if sess.CreatedAt.IsZero() {
				sess.CreatedAt = sess.UpdatedAt
			}
			if s.store != nil {
				_ = s.store.SaveSession(ctx, *sess)
			}
		}
		return trimmed
	}
	if sess != nil {
		return strings.TrimSpace(sess.Workspace)
	}
	return ""
}

func ensureSessionContext(ctx context.Context, sessionID, workspace string) context.Context {
	rmeta := providerruntime.RequestMetadataFromContext(ctx)
	trimmedWS := strings.TrimSpace(workspace)
	if rmeta.SessionID == sessionID && (trimmedWS == "" || rmeta.Workspace == trimmedWS) {
		return ctx
	}
	if rmeta.SessionID == "" {
		rmeta.SessionID = sessionID
	}
	if trimmedWS != "" {
		rmeta.Workspace = trimmedWS
	}
	if rmeta.Mode == "" {
		rmeta.Mode = "balanced"
	}
	return providerruntime.WithRequestMetadata(ctx, rmeta)
}

func mergeUniqueStrings(slices ...[]string) []string {
	seen := make(map[string]struct{})
	var out []string
	for _, sl := range slices {
		for _, item := range sl {
			trimmed := strings.TrimSpace(item)
			if trimmed == "" {
				continue
			}
			if _, exists := seen[trimmed]; !exists {
				seen[trimmed] = struct{}{}
				out = append(out, trimmed)
			}
		}
	}
	return out
}

func isTemporaryRouteDecision(dec runtimespi.RouteDecision) bool {
	if dec.FastPath || len(dec.RequiredTags) > 0 || dec.Mode == "planner" {
		return true
	}
	if dec.Meta != nil && strings.TrimSpace(dec.Meta["role"]) != "" {
		return true
	}
	return false
}

// routeAndResolveModel consults s.router.Route and resolves the best provider/model
// combining caller overrides, route decision tags, system mode tags, and session stickiness.
func (s *AssistantService) routeAndResolveModel(
	ctx context.Context,
	sessionID string,
	message string,
	entry string,
	sess session.Session,
	callerProvider string,
	callerModel string,
) (runtimespi.RouteDecision, string, string) {
	rmeta := providerruntime.RequestMetadataFromContext(ctx)
	routeMeta := map[string]string{
		"entry": entry,
		"mode":  rmeta.Mode,
	}

	routeDec := runtimespi.RouteDecision{
		TargetCore: runtimespi.CorePrimary,
		Mode:       "react",
	}
	if s.router != nil {
		if dec, err := s.router.Route(ctx, sessionID, message, routeMeta); err == nil {
			if dec.Mode == "" {
				dec.Mode = "react"
			}
			routeDec = dec
		}
	}

	provider := strings.TrimSpace(callerProvider)
	model := strings.TrimSpace(callerModel)

	// If caller explicitly specified both provider and model, honor it directly.
	if provider != "" && model != "" {
		return routeDec, provider, model
	}

	hasRouteTier := isTemporaryRouteDecision(routeDec)

	// Session stickiness: if session already has a healthy active provider and the router
	// did not request a specific fast/deep tier switch, prefer the session's active model.
	if !hasRouteTier && provider == "" && sess.ActiveProvider != "" && proxy.IsProviderHealthy(sess.ActiveProvider) {
		provider = sess.ActiveProvider
		if model == "" {
			model = sess.ActiveModel
		}
	}

	// Query ModelRegistry using combined system mode + route decision tags when provider/model is still unresolved.
	if provider == "" || model == "" {
		cfg, cfgErr := appconfig.LoadDomourConfig()
		if cfgErr == nil {
			mm := cfg.ModeMapping(rmeta.Mode)
			reqTags := mergeUniqueStrings(mm.Require, routeDec.RequiredTags)
			prefTags := mergeUniqueStrings(routeDec.PreferTags, mm.Prefer)

			if p, m, qErr := domourmodel.DefaultRegistry().QueryBestModel(reqTags, prefTags, mm.Exclude); qErr == nil && p != "" && !cfg.IsProviderDisabled(p) && proxy.IsProviderHealthy(p) {
				if provider == "" {
					provider = p
				}
				if model == "" {
					model = m
				}
			} else if len(routeDec.RequiredTags) > 0 {
				// Relax strict RequiredTags from router if no model matched in registry
				if p, m, qErr2 := domourmodel.DefaultRegistry().QueryBestModel(mm.Require, prefTags, mm.Exclude); qErr2 == nil && p != "" && !cfg.IsProviderDisabled(p) && proxy.IsProviderHealthy(p) {
					if provider == "" {
						provider = p
					}
					if model == "" {
						model = m
					}
				}
			}
		}
	}

	// Final fallback to session stickiness if still empty
	if provider == "" && sess.ActiveProvider != "" && proxy.IsProviderHealthy(sess.ActiveProvider) {
		provider = sess.ActiveProvider
		if model == "" {
			model = sess.ActiveModel
		}
	}

	return routeDec, provider, model
}

func (s *AssistantService) compressSessionIfNeeded(ctx context.Context, sess *session.Session) error {
	const KeepRecentMessages = 4
	if len(sess.History) <= KeepRecentMessages {
		return nil
	}

	numToCompress := len(sess.History) - KeepRecentMessages
	messagesToCompress := sess.History[:numToCompress]
	remainingMessages := sess.History[numToCompress:]

	var promptBuilder strings.Builder
	promptBuilder.WriteString("你是一个专业的高级记忆管理助手。请对以下对话进行压缩并整合进现有的记忆摘要中。\n\n")

	if sess.MemorySummary != "" {
		promptBuilder.WriteString("【已有的记忆摘要】:\n")
		promptBuilder.WriteString(sess.MemorySummary)
		promptBuilder.WriteString("\n\n")
	}

	promptBuilder.WriteString("【需要新增并整合进摘要的对话历史】:\n")
	for _, msg := range messagesToCompress {
		promptBuilder.WriteString(fmt.Sprintf("%s: %s\n", msg.Role, msg.Content))
	}

	promptBuilder.WriteString("\n【任务要求】:\n")
	promptBuilder.WriteString("1. 精炼并输出最新的全局会话摘要。控制在 200 字以内。\n")
	promptBuilder.WriteString("2. 重点保留：用户目的、涉及的文件路径、已有的技术选型/结论、核心配置、未完成的待办事项。\n")
	promptBuilder.WriteString("3. 不要包含任何客套话、解释或 Markdown Fences，只输出最终的纯文本摘要。")

	reqSens := sess.EffectiveSensitivity()
	for _, msg := range messagesToCompress {
		reqSens = security.MaxSensitivityLevel(reqSens, security.NormalizeSensitivity(msg.Sensitivity))
	}
	if reqSens != security.SensitivityUnknown {
		pc, _ := security.PrivacyContextFromContext(ctx)
		pc.RequiredLevel = security.MaxSensitivityLevel(pc.RequiredLevel, reqSens)
		if pc.Source == "" {
			pc.Source = "session_compress"
		}
		ctx = security.WithPrivacyContext(ctx, pc)
	}
	brainClient, err := s.engine.Cognitor().GetClientWithOverride(ctx, "chat", sess.ActiveProvider, sess.ActiveModel)
	if err != nil {
		return fmt.Errorf("failed to resolve brain client for session compression: %w", err)
	}

	messages := []*schema.Message{
		schema.SystemMessage(promptBuilder.String()),
	}

	resp, err := brainClient.GenerateText(ctx, messages)
	if err != nil {
		return fmt.Errorf("failed to generate session summary: %w", err)
	}

	sess.MemorySummary = strings.TrimSpace(resp.Content)
	sess.History = remainingMessages

	if len(messagesToCompress) > 0 {
		sess.CompressedSeqMax = messagesToCompress[len(messagesToCompress)-1].Seq
	}

	return nil
}
