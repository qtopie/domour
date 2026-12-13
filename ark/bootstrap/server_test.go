package bootstrap

import (
	"context"
	"testing"

	"github.com/qtopie/domour/ark/spi/capability"
	"google.golang.org/grpc"
)

type stubBootTaskManager struct{}

func (stubBootTaskManager) Start(context.Context, capability.TaskStartRequest) (capability.TaskInfo, error) {
	return capability.TaskInfo{}, nil
}
func (stubBootTaskManager) List() []capability.TaskInfo                  { return nil }
func (stubBootTaskManager) Status(string) (capability.TaskStatus, error) { return capability.TaskStatus{}, nil }
func (stubBootTaskManager) SendInput(string, string) error               { return nil }
func (stubBootTaskManager) Kill(string) error                            { return nil }
func (stubBootTaskManager) Close() error                                 { return nil }

type stubBootQuestionAsker struct{}

func (stubBootQuestionAsker) Ask(context.Context, capability.AskQuestionRequest) (capability.AskQuestionResponse, error) {
	return capability.AskQuestionResponse{}, nil
}

type stubBootScheduler struct{}

func (stubBootScheduler) Create(context.Context, capability.ScheduleCreateRequest) (capability.ScheduleInfo, error) {
	return capability.ScheduleInfo{}, nil
}
func (stubBootScheduler) List() []capability.ScheduleInfo { return nil }
func (stubBootScheduler) Cancel(string) error             { return nil }
func (stubBootScheduler) Close() error                    { return nil }

func TestBootstrapOptions_AcceptCapabilitySPI(t *testing.T) {
	var o options
	for _, opt := range []Option{
		WithTaskManager(stubBootTaskManager{}),
		WithQuestionAsker(stubBootQuestionAsker{}),
		WithStepHandler(func(string, []capability.PlanStep) {}),
		WithScheduler(stubBootScheduler{}),
		WithScheduleTriggerHandler(func(capability.ScheduleEvent) {}),
		WithSandboxPolicy(capability.DefaultSandboxPolicy()),
	} {
		opt(&o)
	}
	if o.taskManager == nil || o.questionAsker == nil || o.stepHandler == nil || o.scheduler == nil || o.scheduleHandler == nil || o.sandboxPolicy == nil {
		t.Fatal("expected all capability SPI options to populate bootstrap options")
	}
}

func TestRunWithGRPCServer(t *testing.T) {
	t.Setenv("DOMOUR_INTERNAL_HTTP_ADDRESS", "127.0.0.1:0")
	s := grpc.NewServer()

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel immediately so background loop terminates gracefully

	err := Run(ctx, WithGRPCServer(s))
	if err != nil && err != context.Canceled {
		t.Fatalf("Run failed: %v", err)
	}
}
