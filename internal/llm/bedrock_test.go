package llm

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"

	"github.com/baldur/machinefriends/internal/config"
)

func TestToBedrockMessages(t *testing.T) {
	system, msgs := toBedrockMessages([]Message{
		{Role: "system", Content: "be brief"},
		{Role: "assistant", Content: "earlier reply"},
		{Role: "user", Content: "one"},
		{Role: "user", Content: "two"},
		{Role: "assistant", Content: ""},
		{Role: "tool", ToolName: "read", Content: "file text"},
	})
	if len(system) != 1 {
		t.Fatalf("system blocks = %d", len(system))
	}
	var roles []string
	for _, m := range msgs {
		roles = append(roles, string(m.Role))
	}
	if strings.Join(roles, ",") != "user,assistant,user" {
		t.Fatalf("roles = %v (must alternate and start with user)", roles)
	}
	last := msgs[2].Content[0].(*types.ContentBlockMemberText).Value
	if !strings.Contains(last, "one\n\ntwo") || !strings.Contains(last, "[tool result: read]") {
		t.Errorf("merged user turn = %q", last)
	}
}

// fakeBedrock answers Converse calls and records their input.
type fakeBedrock struct {
	mu    sync.Mutex
	calls []*bedrockruntime.ConverseInput
	reply string
}

func (f *fakeBedrock) Converse(ctx context.Context, in *bedrockruntime.ConverseInput, _ ...func(*bedrockruntime.Options)) (*bedrockruntime.ConverseOutput, error) {
	f.mu.Lock()
	f.calls = append(f.calls, in)
	f.mu.Unlock()
	return &bedrockruntime.ConverseOutput{
		Output: &types.ConverseOutputMemberMessage{Value: types.Message{Role: types.ConversationRoleAssistant,
			Content: []types.ContentBlock{&types.ContentBlockMemberText{Value: f.reply}}}},
		Usage: &types.TokenUsage{InputTokens: aws.Int32(1000), OutputTokens: aws.Int32(500)},
	}, nil
}

func (f *fakeBedrock) ConverseStream(ctx context.Context, in *bedrockruntime.ConverseStreamInput, _ ...func(*bedrockruntime.Options)) (*bedrockruntime.ConverseStreamOutput, error) {
	return nil, errors.New("streaming is not faked")
}

func useFakeBedrock(t *testing.T, reply string) *fakeBedrock {
	f := &fakeBedrock{reply: reply}
	prevNew := newBedrockClient
	bedrockMu.Lock()
	bedrockClients = map[string]bedrockAPI{}
	bedrockMu.Unlock()
	newBedrockClient = func(context.Context, string) (bedrockAPI, error) { return f, nil }
	t.Cleanup(func() {
		newBedrockClient = prevNew
		bedrockMu.Lock()
		bedrockClients = map[string]bedrockAPI{}
		bedrockMu.Unlock()
	})
	return f
}

func TestBedrockChatCostsAndBudget(t *testing.T) {
	cfg := testHome(t)
	f := useFakeBedrock(t, "hi there")
	model := "bedrock:qwen.qwen3-coder-30b-a3b-v1:0"
	req := ChatRequest{Model: model, Messages: []Message{{Role: "user", Content: "hello"}},
		Options: map[string]any{"temperature": 0.3, "num_predict": 100, "num_ctx": 8000}}

	reply, st, err := Complete(context.Background(), req, nil)
	if err != nil {
		t.Fatal(err)
	}
	if reply.Content != "hi there" || st.PromptTokens != 1000 || st.OutputTokens != 500 || !st.Cloud {
		t.Errorf("reply=%q stats=%+v", reply.Content, st)
	}
	want := 1000*0.18/1e6 + 500*0.70/1e6
	if diff := st.Cost - want; diff > 1e-9 || diff < -1e-9 {
		t.Errorf("cost = %v, want %v", st.Cost, want)
	}
	in := f.calls[0]
	if aws.ToString(in.ModelId) != "qwen.qwen3-coder-30b-a3b-v1:0" || aws.ToInt32(in.InferenceConfig.MaxTokens) != 100 ||
		aws.ToFloat32(in.InferenceConfig.Temperature) != 0.3 {
		t.Errorf("request = %+v", in.InferenceConfig)
	}
	if got := SpentToday(); got-want > 1e-9 || want-got > 1e-9 {
		t.Errorf("ledger total = %v, want %v", got, want)
	}

	cfg.Bedrock.DailyBudgetUSD = want // spent exactly the budget: the next call must be refused
	config.Save(cfg)
	if _, _, err := Complete(context.Background(), req, nil); !errors.Is(err, ErrBudget) {
		t.Errorf("expected the budget to stop the call, got %v", err)
	}
	if len(f.calls) != 1 {
		t.Error("a refused call must not reach Bedrock")
	}
}

// testHome points MF_HOME at a temporary folder (testkit.Home can't be used
// here: testkit imports llm).
func testHome(t *testing.T) config.Config {
	t.Helper()
	t.Setenv("MF_HOME", t.TempDir())
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}
