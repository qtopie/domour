// Package bootstrap handles the initialization, dependency injection, and
// application lifecycle management for the Domour agent runtime.
package bootstrap

import (
	"context"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"

	"github.com/qtopie/domour/ark/session"
	domourskill "github.com/qtopie/domour/ark/skill"
	"github.com/qtopie/domour/ark/spi/capability"
	"github.com/qtopie/domour/ark/spi/cognition"
	infraspi "github.com/qtopie/domour/ark/spi/infra"
	runtimespi "github.com/qtopie/domour/ark/spi/runtime"
	"github.com/qtopie/domour/ark/spi/security"
	"github.com/qtopie/domour/ark/telemetry"
	domourtool "github.com/qtopie/domour/ark/tool"
	"github.com/qtopie/domour/internal/app/assistant"
	"github.com/qtopie/domour/internal/brain"
	"github.com/qtopie/domour/internal/config"
	db "github.com/qtopie/domour/internal/infra/db"
	"github.com/qtopie/domour/internal/infra/eventbus"
	"google.golang.org/grpc"
)

var activeServices sync.Map

// ActiveServiceForServer returns the AssistantService registered on s via RegisterAssistantServices, if any.
func ActiveServiceForServer(s *grpc.Server) *assistant.AssistantService {
	if s == nil {
		return nil
	}
	if val, ok := activeServices.Load(s); ok {
		if svc, ok := val.(*assistant.AssistantService); ok {
			return svc
		}
	}
	return nil
}

// Run initializes the application by loading configuration, assembling
// bionic components, and starting all background neural event loops.
// It blocks until the context is canceled or a critical error occurs.
func Run(ctx context.Context, opts ...Option) error {
	cfg, err := config.LoadDomourConfig()
	if err != nil {
		// Let NewApp handle the error or use defaults if cfg is nil
	}

	// Load skills from configured skills directories.
	// Multiple directories can be separated by commas.
	if cfg.SkillsDir != "" {
		dirs := strings.Split(cfg.SkillsDir, ",")
		for i, d := range dirs {
			trimmed := strings.TrimSpace(d)
			dirs[i] = trimmed
			_ = os.MkdirAll(trimmed, 0755)
		}
		if loaded, err := domourskill.LoadFromDirs(dirs...); err != nil {
			log.Printf("Warning: failed to load skills: %v\n", err)
		} else if len(loaded) > 0 {
			log.Printf("Loaded %d skill(s) from %d dir(s)\n", len(loaded), len(dirs))
		}
	}

	// Load MCP tools from configured MCP directories.
	// Multiple directories can be separated by commas.
	if cfg.MCPDir != "" {
		dirs := strings.Split(cfg.MCPDir, ",")
		for i, d := range dirs {
			trimmed := strings.TrimSpace(d)
			dirs[i] = trimmed
			_ = os.MkdirAll(trimmed, 0755)
		}
		if loaded, err := domourtool.LoadFromDirs(dirs...); err != nil {
			log.Printf("Warning: failed to load tools: %v\n", err)
		} else if len(loaded) > 0 {
			log.Printf("Loaded %d tool(s) from %d dir(s)\n", len(loaded), len(dirs))
		}
	}

	// Initialize Telemetry
	shutdown, err := telemetry.Setup(ctx, telemetry.Config{
		ServiceName:    cfg.TelemetryServiceName(),
		ServiceVersion: cfg.TelemetryServiceVersion(),
		Endpoint:       cfg.TelemetryEndpoint(),
		Sampler:        cfg.TelemetrySampler(),
		UseStdout:      cfg.TelemetryUseStdout(),
	})
	if err != nil {
		log.Printf("Warning: failed to setup telemetry: %v\n", err)
	} else if shutdown != nil {
		defer func() {
			if err := shutdown(context.Background()); err != nil {
				log.Printf("Error: failed to shutdown telemetry: %v\n", err)
			}
		}()
	}

	var o options
	for _, opt := range opts {
		opt(&o)
	}

	appOpts := []assistant.AppOption{}
	if o.store != nil {
		appOpts = append(appOpts, assistant.WithStore(o.store))
	}
	if o.orchestrator != nil {
		appOpts = append(appOpts, assistant.WithOrchestrator(o.orchestrator))
	}
	if o.orchestratorWrapper != nil {
		appOpts = append(appOpts, assistant.WithOrchestratorWrapper(o.orchestratorWrapper))
	}
	if o.eventBus != nil {
		appOpts = append(appOpts, assistant.WithEventBus(o.eventBus))
	}
	if o.router != nil {
		appOpts = append(appOpts, assistant.WithRouter(o.router))
	}
	if o.securityGate != nil {
		domourtool.SetSecurityGate(o.securityGate)
		appOpts = append(appOpts, assistant.WithSecurityGate(o.securityGate))
	}
	if o.taskManager != nil {
		appOpts = append(appOpts, assistant.WithTaskManager(o.taskManager))
	}
	if o.questionAsker != nil {
		appOpts = append(appOpts, assistant.WithQuestionAsker(o.questionAsker))
	}
	if o.stepHandler != nil {
		appOpts = append(appOpts, assistant.WithStepHandler(o.stepHandler))
	}
	if o.scheduler != nil {
		appOpts = append(appOpts, assistant.WithScheduler(o.scheduler))
	}
	if o.scheduleHandler != nil {
		appOpts = append(appOpts, assistant.WithScheduleTriggerHandler(o.scheduleHandler))
	}
	if o.sandboxPolicy != nil {
		appOpts = append(appOpts, assistant.WithSandboxPolicy(*o.sandboxPolicy))
	}
	if len(o.executionPolicies) > 0 {
		appOpts = append(appOpts, assistant.WithExecutionPolicies(o.executionPolicies))
	}
	if o.deepMemoryStore != nil {
		appOpts = append(appOpts, assistant.WithDeepMemoryStore(o.deepMemoryStore))
	}
	for _, p := range o.sensorProbes {
		appOpts = append(appOpts, assistant.WithSensorProbe(p))
	}
	for _, h := range o.reflexHandlers {
		appOpts = append(appOpts, assistant.WithReflexHandler(h))
	}
	if o.notificationSink != nil {
		appOpts = append(appOpts, assistant.WithNotificationSink(o.notificationSink))
	}
	if o.approvalGate != nil {
		appOpts = append(appOpts, assistant.WithApprovalGate(o.approvalGate))
	} else if o.securityGate != nil {
		appOpts = append(appOpts, assistant.WithApprovalGate(security.NewApprovalGateAdapter(o.securityGate)))
	}
	if o.securityGate != nil {
		domourtool.SetSecurityGate(o.securityGate)
		appOpts = append(appOpts, assistant.WithSecurityGate(o.securityGate))
	}
	if o.taskManager != nil {
		appOpts = append(appOpts, assistant.WithTaskManager(o.taskManager))
	}
	if o.questionAsker != nil {
		appOpts = append(appOpts, assistant.WithQuestionAsker(o.questionAsker))
	}
	if o.stepHandler != nil {
		appOpts = append(appOpts, assistant.WithStepHandler(o.stepHandler))
	}
	if o.scheduler != nil {
		appOpts = append(appOpts, assistant.WithScheduler(o.scheduler))
	}
	if o.scheduleHandler != nil {
		appOpts = append(appOpts, assistant.WithScheduleTriggerHandler(o.scheduleHandler))
	}
	if o.sandboxPolicy != nil {
		appOpts = append(appOpts, assistant.WithSandboxPolicy(*o.sandboxPolicy))
	}
	if o.consciousnessCfg != nil {
		appOpts = append(appOpts, assistant.WithConsciousnessConfig(*o.consciousnessCfg))
	}

	app, err := assistant.NewApp(&cfg, appOpts...)
	if err != nil {
		return fmt.Errorf("failed to create app: %w", err)
	}

	if o.grpcServer != nil {
		if svc := ActiveServiceForServer(o.grpcServer); svc != nil {
			var svcOpts []assistant.AssistantServiceOption
			if o.orchestrator != nil {
				svcOpts = append(svcOpts, assistant.WithServiceOrchestrator(o.orchestrator))
			}
			if o.orchestratorWrapper != nil {
				svcOpts = append(svcOpts, assistant.WithServiceOrchestratorWrapper(o.orchestratorWrapper))
			}
			if o.eventBus != nil {
				svcOpts = append(svcOpts, assistant.WithServiceEventBus(o.eventBus))
			}
			if o.router != nil {
				svcOpts = append(svcOpts, assistant.WithServiceRouter(o.router))
			}
			if len(o.executionPolicies) > 0 {
				svcOpts = append(svcOpts, assistant.WithServiceExecutionPolicies(o.executionPolicies))
			}
			if o.deepMemoryStore != nil {
				svcOpts = append(svcOpts, assistant.WithServiceDeepMemoryStore(o.deepMemoryStore))
			}
			if o.taskManager != nil {
				svcOpts = append(svcOpts, assistant.WithServiceTaskManager(o.taskManager))
			}
			if o.questionAsker != nil {
				svcOpts = append(svcOpts, assistant.WithServiceQuestionAsker(o.questionAsker))
			}
			if o.stepHandler != nil {
				svcOpts = append(svcOpts, assistant.WithServiceStepHandler(o.stepHandler))
			}
			if o.scheduler != nil {
				svcOpts = append(svcOpts, assistant.WithServiceScheduler(o.scheduler))
			}
			if o.scheduleHandler != nil {
				svcOpts = append(svcOpts, assistant.WithServiceScheduleTriggerHandler(o.scheduleHandler))
			}
			if o.sandboxPolicy != nil {
				svcOpts = append(svcOpts, assistant.WithServiceSandboxPolicy(*o.sandboxPolicy))
			}
			if o.securityGate != nil {
				svcOpts = append(svcOpts, assistant.WithServiceSecurityGate(o.securityGate))
			}
			svc.RebindOptions(o.store, svcOpts...)
		}
		// If using shared gRPC server, we only need to start background loops (HTTP, engine)
		return app.RunBackground(ctx)
	}

	return app.Run(ctx)
}

// Option defines a functional option for the Run method.
type Option func(*options)

type options struct {
	grpcServer          *grpc.Server
	store               session.SessionStore
	orchestrator        infraspi.AgentOrchestrator
	orchestratorWrapper func(infraspi.AgentOrchestrator) infraspi.AgentOrchestrator
	eventBus            eventbus.EventBus
	router              runtimespi.Router
	executionPolicies   map[cognition.ExecutionMode]cognition.ModeExecutionPolicy
	deepMemoryStore     cognition.DeepMemoryStore
	sensorProbes        []cognition.SensorProbe
	reflexHandlers      []cognition.ReflexHandler
	notificationSink    cognition.NotificationSink
	approvalGate        cognition.ApprovalGate
	securityGate        security.SecurityGate
	taskManager         capability.TaskManager
	questionAsker       capability.QuestionAsker
	stepHandler         capability.StepHandler
	scheduler           capability.Scheduler
	scheduleHandler     capability.ScheduleTriggerHandler
	sandboxPolicy       *capability.SandboxPolicy
	consciousnessCfg    *brain.ConsciousnessConfig
}

// WithExecutionPolicies configures mode-aware execution policies for chat/copilot/autopilot.
func WithExecutionPolicies(policies map[cognition.ExecutionMode]cognition.ModeExecutionPolicy) Option {
	return func(o *options) {
		o.executionPolicies = policies
	}
}

// WithDeepMemoryStore injects a custom DeepMemoryStore implementation.
func WithDeepMemoryStore(store cognition.DeepMemoryStore) Option {
	return func(o *options) {
		o.deepMemoryStore = store
	}
}

// WithSensorProbe registers an additional SensorProbe for awake introspection.
func WithSensorProbe(probe cognition.SensorProbe) Option {
	return func(o *options) {
		if probe != nil {
			o.sensorProbes = append(o.sensorProbes, probe)
		}
	}
}

// WithReflexHandler registers an additional Cerebellum ReflexHandler.
func WithReflexHandler(handler cognition.ReflexHandler) Option {
	return func(o *options) {
		if handler != nil {
			o.reflexHandlers = append(o.reflexHandlers, handler)
		}
	}
}

// WithNotificationSink injects a NotificationSink for introspection & sleep alerts.
func WithNotificationSink(sink cognition.NotificationSink) Option {
	return func(o *options) {
		o.notificationSink = sink
	}
}

// WithApprovalGate injects an ApprovalGate for high-risk remediation proposals.
func WithApprovalGate(gate cognition.ApprovalGate) Option {
	return func(o *options) {
		o.approvalGate = gate
	}
}

// WithSecurityGate injects a unified SecurityGate for AI agent authorization and auditing.
func WithSecurityGate(gate security.SecurityGate) Option {
	return func(o *options) {
		o.securityGate = gate
	}
}

// WithTaskManager injects a custom TaskManager (e.g. star task) for background run_command/manage_task.
func WithTaskManager(tm capability.TaskManager) Option {
	return func(o *options) {
		o.taskManager = tm
	}
}

// WithQuestionAsker injects a host QuestionAsker for ask_question.
func WithQuestionAsker(qa capability.QuestionAsker) Option {
	return func(o *options) {
		o.questionAsker = qa
	}
}

// WithStepHandler registers a callback for update_steps checklist changes.
func WithStepHandler(fn capability.StepHandler) Option {
	return func(o *options) {
		o.stepHandler = fn
	}
}

// WithScheduler injects a custom Scheduler for the schedule tool.
func WithScheduler(sched capability.Scheduler) Option {
	return func(o *options) {
		o.scheduler = sched
	}
}

// WithScheduleTriggerHandler registers a callback invoked when the default LocalScheduler fires.
func WithScheduleTriggerHandler(fn capability.ScheduleTriggerHandler) Option {
	return func(o *options) {
		o.scheduleHandler = fn
	}
}

// WithSandboxPolicy configures the built-in tool SandboxPolicy.
func WithSandboxPolicy(policy capability.SandboxPolicy) Option {
	return func(o *options) {
		p := policy
		o.sandboxPolicy = &p
	}
}

// WithConsciousnessConfig configures the awake introspection daemon.
func WithConsciousnessConfig(cfg brain.ConsciousnessConfig) Option {
	return func(o *options) {
		o.consciousnessCfg = &cfg
	}
}

// WithGRPCServer allows passing an existing gRPC server to reuse.
func WithGRPCServer(s *grpc.Server) Option {
	return func(o *options) {
		o.grpcServer = s
	}
}

// WithStore allows passing a custom session store/manager.
func WithStore(store session.SessionStore) Option {
	return func(o *options) {
		o.store = store
	}
}

// WithOrchestrator allows passing a custom agent workflow orchestrator.
func WithOrchestrator(orch infraspi.AgentOrchestrator) Option {
	return func(o *options) {
		o.orchestrator = orch
	}
}

// WithOrchestratorWrapper wraps the default LocalOrchestrator after cognition hooks are bound.
func WithOrchestratorWrapper(fn func(infraspi.AgentOrchestrator) infraspi.AgentOrchestrator) Option {
	return func(o *options) {
		o.orchestratorWrapper = fn
	}
}

// WithEventBus allows passing a custom event bus.
func WithEventBus(eb eventbus.EventBus) Option {
	return func(o *options) {
		o.eventBus = eb
	}
}

// WithRouter allows passing a custom request router.
func WithRouter(r runtimespi.Router) Option {
	return func(o *options) {
		o.router = r
	}
}

// RegisterAssistantServices initializes the assistant and registers its gRPC services
// onto the provided server. This allows embedding Domour into a host process.
func RegisterAssistantServices(s *grpc.Server, opts ...Option) error {
	cfg, _ := config.LoadDomourConfig()
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	var appOpts []assistant.AppOption
	if o.store != nil {
		appOpts = append(appOpts, assistant.WithStore(o.store))
	} else {
		// Use lightweight in-memory store until bootstrap.Run injects the host's store
		appOpts = append(appOpts, assistant.WithStore(db.NewMemoryStore()))
	}
	if o.orchestrator != nil {
		appOpts = append(appOpts, assistant.WithOrchestrator(o.orchestrator))
	}
	if o.orchestratorWrapper != nil {
		appOpts = append(appOpts, assistant.WithOrchestratorWrapper(o.orchestratorWrapper))
	}
	if o.eventBus != nil {
		appOpts = append(appOpts, assistant.WithEventBus(o.eventBus))
	}
	if o.router != nil {
		appOpts = append(appOpts, assistant.WithRouter(o.router))
	}
	if o.securityGate != nil {
		domourtool.SetSecurityGate(o.securityGate)
		appOpts = append(appOpts, assistant.WithSecurityGate(o.securityGate))
	}
	if o.taskManager != nil {
		appOpts = append(appOpts, assistant.WithTaskManager(o.taskManager))
	}
	if o.questionAsker != nil {
		appOpts = append(appOpts, assistant.WithQuestionAsker(o.questionAsker))
	}
	if o.stepHandler != nil {
		appOpts = append(appOpts, assistant.WithStepHandler(o.stepHandler))
	}
	if o.scheduler != nil {
		appOpts = append(appOpts, assistant.WithScheduler(o.scheduler))
	}
	if o.scheduleHandler != nil {
		appOpts = append(appOpts, assistant.WithScheduleTriggerHandler(o.scheduleHandler))
	}
	if o.sandboxPolicy != nil {
		appOpts = append(appOpts, assistant.WithSandboxPolicy(*o.sandboxPolicy))
	}
	app, err := assistant.NewApp(&cfg, appOpts...)
	if err != nil {
		return err
	}
	if err := app.RegisterGRPC(s); err != nil {
		return err
	}
	if svc := app.Service(); svc != nil {
		activeServices.Store(s, svc)
	}
	return nil
}
