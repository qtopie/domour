package assistant

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/qtopie/domour/ark/session"
	"github.com/qtopie/domour/ark/spi/capability"
	"github.com/qtopie/domour/ark/spi/cognition"
	runtimespi "github.com/qtopie/domour/ark/spi/runtime"
	"github.com/qtopie/domour/ark/spi/security"
	"github.com/qtopie/domour/ark/telemetry"
	autopilotpb "github.com/qtopie/domour/gen/assistant/autopilot"
	chatpb "github.com/qtopie/domour/gen/assistant/chat"
	copilotpb "github.com/qtopie/domour/gen/assistant/copilot"
	internalgrpc "github.com/qtopie/domour/internal/app/api/grpc"
	internalhttp "github.com/qtopie/domour/internal/app/api/http"
	"github.com/qtopie/domour/internal/brain"
	"github.com/qtopie/domour/internal/config"
	"github.com/qtopie/domour/internal/engine"
	db "github.com/qtopie/domour/internal/infra/db"
	"github.com/qtopie/domour/internal/infra/eventbus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/reflection"
)

type App struct {
	cfg               config.DomourConfig
	store             session.SessionStore
	orchestrator      engine.AgentOrchestrator
	orchWrapper       func(engine.AgentOrchestrator) engine.AgentOrchestrator
	eventBus          eventbus.EventBus
	router            runtimespi.Router
	executionPolicies map[cognition.ExecutionMode]cognition.ModeExecutionPolicy
	deepMemoryStore   cognition.DeepMemoryStore
	sensorProbes      []cognition.SensorProbe
	reflexHandlers    []cognition.ReflexHandler
	notificationSink  cognition.NotificationSink
	approvalGate      cognition.ApprovalGate
	securityGate      security.SecurityGate
	taskManager       capability.TaskManager
	questionAsker     capability.QuestionAsker
	stepHandler       capability.StepHandler
	scheduler         capability.Scheduler
	scheduleHandler   capability.ScheduleTriggerHandler
	sandboxPolicy     *capability.SandboxPolicy
	consciousnessCfg  *brain.ConsciousnessConfig
	sleepCfg          *brain.SleepConfig
	consciousness     *brain.ConsciousnessDaemon
	sleepConsolidator *brain.SleepConsolidator
	service           *AssistantService

	grpcAddr string
	httpAddr string
}

type AppOption func(*App)

func WithStore(store session.SessionStore) AppOption {
	return func(a *App) {
		a.store = store
	}
}

func WithOrchestrator(orch engine.AgentOrchestrator) AppOption {
	return func(a *App) {
		a.orchestrator = orch
	}
}

func WithOrchestratorWrapper(fn func(engine.AgentOrchestrator) engine.AgentOrchestrator) AppOption {
	return func(a *App) {
		a.orchWrapper = fn
	}
}

func WithEventBus(eb eventbus.EventBus) AppOption {
	return func(a *App) {
		a.eventBus = eb
	}
}

func WithRouter(r runtimespi.Router) AppOption {
	return func(a *App) {
		a.router = r
	}
}

func WithExecutionPolicies(policies map[cognition.ExecutionMode]cognition.ModeExecutionPolicy) AppOption {
	return func(a *App) {
		a.executionPolicies = policies
	}
}

func WithDeepMemoryStore(store cognition.DeepMemoryStore) AppOption {
	return func(a *App) {
		a.deepMemoryStore = store
	}
}

func WithSensorProbe(probe cognition.SensorProbe) AppOption {
	return func(a *App) {
		if probe != nil {
			a.sensorProbes = append(a.sensorProbes, probe)
		}
	}
}

func WithReflexHandler(handler cognition.ReflexHandler) AppOption {
	return func(a *App) {
		if handler != nil {
			a.reflexHandlers = append(a.reflexHandlers, handler)
		}
	}
}

func WithNotificationSink(sink cognition.NotificationSink) AppOption {
	return func(a *App) {
		a.notificationSink = sink
	}
}

func WithApprovalGate(gate cognition.ApprovalGate) AppOption {
	return func(a *App) {
		a.approvalGate = gate
	}
}

func WithSecurityGate(gate security.SecurityGate) AppOption {
	return func(a *App) {
		a.securityGate = gate
	}
}

func WithTaskManager(tm capability.TaskManager) AppOption {
	return func(a *App) {
		a.taskManager = tm
	}
}

func WithQuestionAsker(qa capability.QuestionAsker) AppOption {
	return func(a *App) {
		a.questionAsker = qa
	}
}

func WithStepHandler(fn capability.StepHandler) AppOption {
	return func(a *App) {
		a.stepHandler = fn
	}
}

func WithScheduler(sched capability.Scheduler) AppOption {
	return func(a *App) {
		a.scheduler = sched
	}
}

func WithScheduleTriggerHandler(fn capability.ScheduleTriggerHandler) AppOption {
	return func(a *App) {
		a.scheduleHandler = fn
	}
}

func WithSandboxPolicy(policy capability.SandboxPolicy) AppOption {
	return func(a *App) {
		p := policy
		a.sandboxPolicy = &p
	}
}

func WithConsciousnessConfig(cfg brain.ConsciousnessConfig) AppOption {
	return func(a *App) {
		a.consciousnessCfg = &cfg
	}
}

func WithSleepConfig(cfg brain.SleepConfig) AppOption {
	return func(a *App) {
		a.sleepCfg = &cfg
	}
}

func NewApp(cfg *config.DomourConfig, opts ...AppOption) (*App, error) {
	var actualCfg config.DomourConfig
	if cfg != nil {
		actualCfg = *cfg
	} else {
		loaded, err := config.LoadDomourConfig()
		if err != nil {
			fmt.Printf("Warning: failed to load config: %v. Using defaults.\n", err)
		}
		actualCfg = loaded
	}

	// Register config provider models (deepseek, etc.) into the global model
	// registry so tag-based mode selection (balanced → flash) can find them.
	RegisterConfigProviderModels(&actualCfg)

	app := &App{
		cfg: actualCfg,
	}

	for _, opt := range opts {
		opt(app)
	}

	if app.store == nil {
		app.store = InitStore(&actualCfg)
	}
	if app.router == nil {
		app.router = runtimespi.NewDefaultDualPathwayRouter()
	}
	if app.deepMemoryStore == nil {
		if strings.TrimSpace(actualCfg.DataDir) != "" {
			app.deepMemoryStore = brain.NewFileDeepMemoryStore(filepath.Join(actualCfg.DataDir, "deep_memory.json"))
		} else {
			app.deepMemoryStore = brain.NewInMemoryDeepMemoryStore()
		}
	}

	consCfg := brain.DefaultConsciousnessConfig()
	if app.consciousnessCfg != nil {
		consCfg = *app.consciousnessCfg
	}
	daemon := brain.NewConsciousnessDaemon(consCfg)
	daemon.SetMemoryStore(app.deepMemoryStore)
	for _, p := range app.sensorProbes {
		daemon.AddProbe(p)
	}
	for _, h := range app.reflexHandlers {
		daemon.AddReflexHandler(h)
	}
	if app.notificationSink != nil {
		daemon.SetNotificationSink(app.notificationSink)
	}
	if app.approvalGate != nil {
		daemon.SetApprovalGate(app.approvalGate)
	}
	app.consciousness = daemon

	sleepCfg := brain.DefaultSleepConfig()
	if app.sleepCfg != nil {
		sleepCfg = *app.sleepCfg
	}
	app.sleepConsolidator = brain.NewSleepConsolidator(sleepCfg, app.deepMemoryStore, nil)

	return app, nil
}

func (a *App) GRPCAddr() string           { return a.grpcAddr }
func (a *App) HTTPAddr() string           { return a.httpAddr }
func (a *App) Service() *AssistantService { return a.service }

// NewService constructs an AssistantService configured with the app's SPI dependencies.
func (a *App) NewService() (*AssistantService, error) {
	cognitorClient := engine.NewReloadableCognitorClient()
	executorClient, err := engine.NewConfiguredExecutorClient()
	if err != nil {
		return nil, fmt.Errorf("failed to init executor client: %w", err)
	}
	eng := engine.NewEngine(cognitorClient, executorClient)

	var svcOpts []AssistantServiceOption
	if a.orchestrator != nil {
		svcOpts = append(svcOpts, WithServiceOrchestrator(a.orchestrator))
	}
	if a.orchWrapper != nil {
		svcOpts = append(svcOpts, WithServiceOrchestratorWrapper(a.orchWrapper))
	}
	if a.eventBus != nil {
		svcOpts = append(svcOpts, WithServiceEventBus(a.eventBus))
	}
	if a.router != nil {
		svcOpts = append(svcOpts, WithServiceRouter(a.router))
	}
	if len(a.executionPolicies) > 0 {
		svcOpts = append(svcOpts, WithServiceExecutionPolicies(a.executionPolicies))
	}
	if a.deepMemoryStore != nil {
		svcOpts = append(svcOpts, WithServiceDeepMemoryStore(a.deepMemoryStore))
		recallEnabled := a.cfg.Cognition.RecallEnabled == nil || *a.cfg.Cognition.RecallEnabled
		if recallEnabled {
			svcOpts = append(svcOpts, WithServicePreTurnHook(brain.NewDeepMemoryPreTurnHook(
				a.deepMemoryStore,
				a.cfg.Cognition.RecallTopK,
				a.cfg.Cognition.RecallMinConf,
				a.cfg.Cognition.RecallMaxChars,
			)))
		}
	}
	if a.sleepConsolidator != nil {
		svcOpts = append(svcOpts, WithServiceSleepConsolidator(a.sleepConsolidator))
	}
	if a.taskManager != nil {
		svcOpts = append(svcOpts, WithServiceTaskManager(a.taskManager))
	}
	if a.questionAsker != nil {
		svcOpts = append(svcOpts, WithServiceQuestionAsker(a.questionAsker))
	}
	if a.stepHandler != nil {
		svcOpts = append(svcOpts, WithServiceStepHandler(a.stepHandler))
	}
	if a.scheduler != nil {
		svcOpts = append(svcOpts, WithServiceScheduler(a.scheduler))
	}
	if a.scheduleHandler != nil {
		svcOpts = append(svcOpts, WithServiceScheduleTriggerHandler(a.scheduleHandler))
	}
	if a.sandboxPolicy != nil {
		svcOpts = append(svcOpts, WithServiceSandboxPolicy(*a.sandboxPolicy))
	}
	if a.securityGate != nil {
		svcOpts = append(svcOpts, WithServiceSecurityGate(a.securityGate))
	}
	svc := NewAssistantService(eng, a.store, svcOpts...)
	if a.consciousness != nil {
		a.consciousness.SetReflector(svc)
	}
	if a.deepMemoryStore != nil {
		sleepCfg := brain.DefaultSleepConfig()
		if a.sleepCfg != nil {
			sleepCfg = *a.sleepCfg
		}
		a.sleepConsolidator = brain.NewSleepConsolidator(sleepCfg, a.deepMemoryStore, svc)
		svc.sleepConsolidator = a.sleepConsolidator
	}
	return svc, nil
}

// Consciousness returns the App's awake introspection daemon (for inspection or testing).
func (a *App) Consciousness() *brain.ConsciousnessDaemon { return a.consciousness }

// SleepConsolidator returns the App's sleep memory consolidator (for inspection or testing).
func (a *App) SleepConsolidator() *brain.SleepConsolidator { return a.sleepConsolidator }

// DeepMemoryStore returns the App's DeepMemoryStore.
func (a *App) DeepMemoryStore() cognition.DeepMemoryStore { return a.deepMemoryStore }

func (a *App) startCognitionDaemons(ctx context.Context) {
	if a.consciousness != nil {
		_ = a.consciousness.Start(ctx)
	}
	if a.sleepConsolidator != nil {
		_ = a.sleepConsolidator.Start(ctx)
	}
}

func (a *App) stopCognitionDaemons() {
	if a.consciousness != nil {
		a.consciousness.Stop()
	}
	if a.sleepConsolidator != nil {
		a.sleepConsolidator.Stop()
	}
}

func (a *App) RegisterGRPC(s *grpc.Server) error {
	appService, err := a.NewService()
	if err != nil {
		return err
	}
	a.service = appService

	service, err := internalgrpc.NewServer(appService)
	if err != nil {
		return fmt.Errorf("failed to init agent server: %w", err)
	}

	copilotpb.RegisterCopilotServiceServer(s, service)
	chatpb.RegisterChatServiceServer(s, service)
	autopilotpb.RegisterAutopilotServiceServer(s, service)
	hasReflection := false
	for svcName := range s.GetServiceInfo() {
		if strings.Contains(svcName, "reflection") {
			hasReflection = true
			break
		}
	}
	if !hasReflection {
		reflection.Register(s)
	}

	return nil
}

func (a *App) Run(ctx context.Context) error {
	return a.RunWithNotify(ctx, nil)
}

func (a *App) RunBackground(ctx context.Context) error {
	cognitorClient := engine.NewReloadableCognitorClient()
	executorClient, _ := engine.NewConfiguredExecutorClient()
	eng := engine.NewEngine(cognitorClient, executorClient)

	internalMux, err := internalhttp.NewInternalBrainMux(eng.Cognitor())
	if err != nil {
		return fmt.Errorf("failed to init internal brain mux: %w", err)
	}

	internalAddr := resolveInternalHTTPAddress()
	internalLis, err := net.Listen("tcp", internalAddr)
	if err != nil {
		return fmt.Errorf("failed to listen on internal http %s: %w", internalAddr, err)
	}
	a.httpAddr = internalLis.Addr().String()

	internalServer := &http.Server{
		Handler: internalMux,
	}

	a.startCognitionDaemons(ctx)

	go func() {
		<-ctx.Done()
		a.stopCognitionDaemons()
		_ = internalServer.Shutdown(context.Background())
		_ = internalLis.Close()
		a.store.Close()
	}()

	slog.InfoContext(ctx, "Starting internal brain HTTP", "addr", a.httpAddr)
	if err := internalServer.Serve(internalLis); err != nil && err != http.ErrServerClosed {
		return fmt.Errorf("internal brain HTTP server error: %w", err)
	}

	return nil
}

func (a *App) RunWithNotify(ctx context.Context, ready chan<- struct{}) error {
	grpcServer := grpc.NewServer(
		grpc.ChainUnaryInterceptor(telemetry.UnaryServerInterceptor()),
		grpc.ChainStreamInterceptor(telemetry.StreamServerInterceptor()),
	)
	if err := a.RegisterGRPC(grpcServer); err != nil {
		return err
	}

	cognitorClient := engine.NewReloadableCognitorClient()
	executorClient, err := engine.NewConfiguredExecutorClient()
	if err != nil {
		return fmt.Errorf("failed to init executor client: %w", err)
	}
	eng := engine.NewEngine(cognitorClient, executorClient)

	internalMux, err := internalhttp.NewInternalBrainMux(eng.Cognitor())
	if err != nil {
		return fmt.Errorf("failed to init internal brain mux: %w", err)
	}

	internalAddr := resolveInternalHTTPAddress()
	internalLis, err := net.Listen("tcp", internalAddr)
	if err != nil {
		return fmt.Errorf("failed to listen on internal http %s: %w", internalAddr, err)
	}
	a.httpAddr = internalLis.Addr().String()

	internalServer := &http.Server{
		Handler: internalMux,
	}

	address := resolveAddress()
	lis, err := net.Listen("tcp", address)
	if err != nil {
		internalLis.Close()
		return fmt.Errorf("failed to listen on %s: %w", address, err)
	}
	a.grpcAddr = lis.Addr().String()

	a.startCognitionDaemons(ctx)

	go func() {
		<-ctx.Done()
		a.stopCognitionDaemons()
		grpcServer.GracefulStop()
		_ = internalServer.Shutdown(context.Background())
		_ = internalLis.Close()
		a.store.Close()
	}()

	go func() {
		slog.InfoContext(ctx, "Starting internal brain HTTP", "addr", a.httpAddr)
		if err := internalServer.Serve(internalLis); err != nil && err != http.ErrServerClosed {
			slog.ErrorContext(ctx, "internal brain HTTP server exited", "error", err)
			grpcServer.GracefulStop()
		}
	}()

	if ready != nil {
		close(ready)
	}

	slog.InfoContext(ctx, "Starting process", "addr", a.grpcAddr)
	if err := grpcServer.Serve(lis); err != nil {
		return fmt.Errorf("failed to serve gRPC server: %w", err)
	}
	return nil
}

func InitStore(cfg *config.DomourConfig) session.SessionStore {
	if cfg == nil {
		loaded, _ := config.LoadDomourConfig()
		cfg = &loaded
	}
	if os.Getenv("DOMOUR_STORE") == "memory" {
		fmt.Println("[Bootstrap] Using in-memory Session Store (zero-dependency mode)")
		return db.NewMemoryStore()
	}
	// Default: atomic JSON file store — survives restarts without mmap/SIGBUS risks.
	fileStore, err := db.NewFileStore("")
	if err != nil {
		fmt.Printf("Error: failed to open file session store: %v. Falling back to memory store.\n", err)
		return db.NewMemoryStore()
	}
	fmt.Println("[Bootstrap] Initialized JSON File Session Store (survives restarts)")
	return fileStore
}

func resolveAddress() string {
	if address := strings.TrimSpace(os.Getenv("DOMOUR_ADDRESS")); address != "" {
		return address
	}
	return "127.0.0.1:1234"
}

func resolveInternalHTTPAddress() string {
	if address := strings.TrimSpace(os.Getenv("DOMOUR_INTERNAL_HTTP_ADDRESS")); address != "" {
		return address
	}
	return "127.0.0.1:18080"
}
