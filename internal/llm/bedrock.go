package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"

	"github.com/baldur/machinefriends/internal/config"
)

// Complete sends a chat request to whichever provider serves the model.
func Complete(ctx context.Context, req ChatRequest, onToken func(string)) (Message, Stats, error) {
	if config.IsBedrock(req.Model) {
		return bedrockChat(ctx, req, onToken)
	}
	return chat(ctx, req, onToken)
}

// bedrockAPI is the part of the Bedrock client we use (replaceable in tests).
type bedrockAPI interface {
	Converse(ctx context.Context, in *bedrockruntime.ConverseInput, opts ...func(*bedrockruntime.Options)) (*bedrockruntime.ConverseOutput, error)
	ConverseStream(ctx context.Context, in *bedrockruntime.ConverseStreamInput, opts ...func(*bedrockruntime.Options)) (*bedrockruntime.ConverseStreamOutput, error)
}

var (
	bedrockMu      sync.Mutex
	bedrockClients = map[string]bedrockAPI{}
	// newBedrockClient builds a client for a region; tests replace it.
	newBedrockClient = func(ctx context.Context, region string) (bedrockAPI, error) {
		cfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(region))
		if err != nil {
			return nil, err
		}
		return bedrockruntime.NewFromConfig(cfg), nil
	}
)

func bedrockClient(ctx context.Context, region string) (bedrockAPI, error) {
	bedrockMu.Lock()
	defer bedrockMu.Unlock()
	if c, ok := bedrockClients[region]; ok {
		return c, nil
	}
	c, err := newBedrockClient(ctx, region)
	if err != nil {
		return nil, fmt.Errorf("bedrock: %w", err)
	}
	bedrockClients[region] = c
	return c, nil
}

// ErrBudget means a cloud call would go over the daily budget.
var ErrBudget = errors.New("daily cloud budget reached")

func bedrockChat(ctx context.Context, req ChatRequest, onToken func(string)) (Message, Stats, error) {
	cfg, err := config.Load()
	if err != nil {
		return Message{}, Stats{}, err
	}
	modelID := strings.TrimPrefix(req.Model, config.BedrockPrefix)
	system, msgs := toBedrockMessages(req.Messages)
	if len(msgs) == 0 {
		return Message{}, Stats{}, errors.New("bedrock: nothing to send")
	}

	maxTokens := cfg.Bedrock.MaxTokens
	switch n := req.Options["num_predict"].(type) { // int from /set, float64 from config.json
	case int:
		maxTokens = n
	case float64:
		maxTokens = int(n)
	}
	if maxTokens <= 0 {
		maxTokens = cfg.Bedrock.MaxTokens
	}
	inf := &types.InferenceConfiguration{MaxTokens: aws.Int32(int32(maxTokens))}
	if v, ok := req.Options["temperature"].(float64); ok {
		inf.Temperature = aws.Float32(float32(v))
	}
	if v, ok := req.Options["top_p"].(float64); ok {
		inf.TopP = aws.Float32(float32(v))
	}
	dropRefused(modelID, inf, nil)

	// Worst case for this call: the whole prompt plus a maximum-length reply.
	price := cfg.Price(modelID)
	inEstimate := 0
	for _, m := range req.Messages {
		inEstimate += EstimateTokens(m)
	}
	worst := price.Cost(inEstimate, maxTokens)
	if spent := SpentToday(); spent+worst > cfg.Bedrock.DailyBudgetUSD {
		return Message{}, Stats{}, fmt.Errorf("%w: $%.2f of $%.2f spent today, this call could cost up to $%.3f",
			ErrBudget, spent, cfg.Bedrock.DailyBudgetUSD, worst)
	}

	client, err := bedrockClient(ctx, cfg.Bedrock.Region)
	if err != nil {
		return Message{}, Stats{}, err
	}
	start := time.Now()
	var text strings.Builder
	var inTok, outTok int
	var firstToken time.Time

	if onToken == nil {
		var out *bedrockruntime.ConverseOutput
		for try := 0; ; try++ {
			out, err = client.Converse(ctx, &bedrockruntime.ConverseInput{
				ModelId: aws.String(modelID), Messages: msgs, System: system, InferenceConfig: inf,
			})
			if err == nil || try >= 2 || !dropRefused(modelID, inf, err) {
				break
			}
		}
		if err != nil {
			return Message{}, Stats{}, bedrockError(ctx, err)
		}
		if m, ok := out.Output.(*types.ConverseOutputMemberMessage); ok {
			for _, b := range m.Value.Content {
				if t, ok := b.(*types.ContentBlockMemberText); ok {
					text.WriteString(t.Value)
				}
			}
		}
		if out.Usage != nil {
			inTok, outTok = int(aws.ToInt32(out.Usage.InputTokens)), int(aws.ToInt32(out.Usage.OutputTokens))
		}
	} else {
		var out *bedrockruntime.ConverseStreamOutput
		for try := 0; ; try++ {
			out, err = client.ConverseStream(ctx, &bedrockruntime.ConverseStreamInput{
				ModelId: aws.String(modelID), Messages: msgs, System: system, InferenceConfig: inf,
			})
			if err == nil || try >= 2 || !dropRefused(modelID, inf, err) {
				break
			}
		}
		if err != nil {
			return Message{}, Stats{}, bedrockError(ctx, err)
		}
		stream := out.GetStream()
		defer stream.Close()
		for ev := range stream.Events() {
			switch v := ev.(type) {
			case *types.ConverseStreamOutputMemberContentBlockDelta:
				if d, ok := v.Value.Delta.(*types.ContentBlockDeltaMemberText); ok && d.Value != "" {
					if firstToken.IsZero() {
						firstToken = time.Now()
					}
					text.WriteString(d.Value)
					onToken(d.Value)
				}
			case *types.ConverseStreamOutputMemberMetadata:
				if u := v.Value.Usage; u != nil {
					inTok, outTok = int(aws.ToInt32(u.InputTokens)), int(aws.ToInt32(u.OutputTokens))
				}
			}
		}
		if err := stream.Err(); err != nil {
			if text.Len() > 0 {
				// Cut off mid-reply: the tokens so far are billed, so record an estimate.
				recordSpend(modelID, inEstimate, text.Len()/3, price.Cost(inEstimate, text.Len()/3))
			}
			return Message{}, Stats{}, bedrockError(ctx, err)
		}
	}

	total := time.Since(start)
	stats := Stats{PromptTokens: inTok, OutputTokens: outTok, Total: total, Cost: price.Cost(inTok, outTok), Cloud: true}
	if n, ok := req.Options["num_ctx"].(int); ok {
		stats.NumCtx = n
	}
	// Bedrock sends text in large chunks, so speed is measured over the
	// whole call (network included), with time to first text as prompt time.
	stats.EvalTime = total
	if !firstToken.IsZero() {
		stats.PromptTime = firstToken.Sub(start)
	}
	recordSpend(modelID, inTok, outTok, stats.Cost)
	return Message{Role: "assistant", Content: text.String()}, stats, nil
}

func bedrockError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return fmt.Errorf("bedrock: %w", err)
}

// toBedrockMessages converts a conversation to Converse's format: system
// prompts separate, strictly alternating user/assistant turns starting with
// the user, no empty text blocks. Tool results (native mode) become user text.
func toBedrockMessages(in []Message) ([]types.SystemContentBlock, []types.Message) {
	var system []types.SystemContentBlock
	type turn struct {
		role types.ConversationRole
		text []string
	}
	var turns []turn
	for _, m := range in {
		content := strings.TrimSpace(m.Content)
		if m.Role == "system" {
			if content != "" {
				system = append(system, &types.SystemContentBlockMemberText{Value: content})
			}
			continue
		}
		role := types.ConversationRoleUser
		if m.Role == "assistant" {
			role = types.ConversationRoleAssistant
		}
		if m.Role == "tool" {
			content = "[tool result: " + m.ToolName + "]\n" + content
		}
		if content == "" {
			continue
		}
		if n := len(turns); n > 0 && turns[n-1].role == role {
			turns[n-1].text = append(turns[n-1].text, content)
			continue
		}
		turns = append(turns, turn{role, []string{content}})
	}
	if len(turns) > 0 && turns[0].role != types.ConversationRoleUser {
		turns = append([]turn{{types.ConversationRoleUser, []string{"(continue)"}}}, turns...)
	}
	var msgs []types.Message
	for _, t := range turns {
		msgs = append(msgs, types.Message{Role: t.role, Content: []types.ContentBlock{
			&types.ContentBlockMemberText{Value: strings.Join(t.text, "\n\n")},
		}})
	}
	return system, msgs
}

// --- spend ledger ---

type spendEntry struct {
	Time   time.Time `json:"time"`
	Model  string    `json:"model"`
	In     int       `json:"in"`
	Out    int       `json:"out"`
	Cost   float64   `json:"cost"`
	TaskID string    `json:"task,omitempty"`
}

func spendPath() string { return filepath.Join(config.Home(), "spend.jsonl") }

// CurrentTaskID is set in a task process so spend is attributed to the task.
var CurrentTaskID string

func recordSpend(model string, in, out int, cost float64) {
	os.MkdirAll(config.Home(), 0755)
	f, err := os.OpenFile(spendPath(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		return
	}
	defer f.Close()
	syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	b, _ := json.Marshal(spendEntry{time.Now(), model, in, out, cost, CurrentTaskID})
	f.Write(append(b, '\n'))
}

// SpendSince totals the ledger from a point in time.
func SpendSince(t time.Time) (total float64, byModel map[string]float64) {
	byModel = map[string]float64{}
	data, err := os.ReadFile(spendPath())
	if err != nil {
		return 0, byModel
	}
	for _, line := range strings.Split(string(data), "\n") {
		var e spendEntry
		if json.Unmarshal([]byte(line), &e) != nil || e.Time.Before(t) {
			continue
		}
		total += e.Cost
		byModel[e.Model] += e.Cost
	}
	return total, byModel
}

func StartOfDay() time.Time {
	now := time.Now()
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
}

func SpentToday() float64 {
	total, _ := SpendSince(StartOfDay())
	return total
}

// Some models refuse sampling settings (reasoning models such as Amazon Ergo
// reject temperature). When Bedrock says so, the setting is dropped for that
// model and the call is retried; later calls in this process leave it out.
var (
	refusedMu sync.Mutex
	refused   = map[string]map[string]bool{} // model id -> refused fields
	reRefused = regexp.MustCompile(`(?i)doesn't support the (\w+) field|(\w+) is not supported|unsupported (?:parameter|field):? ?(\w+)`)
)

// dropRefused removes the settings a model refuses from inf. With an error,
// it first learns which setting that was, and reports whether anything
// changed (so the call is worth retrying).
func dropRefused(modelID string, inf *types.InferenceConfiguration, err error) bool {
	refusedMu.Lock()
	defer refusedMu.Unlock()
	if err != nil {
		m := reRefused.FindStringSubmatch(err.Error())
		if m == nil {
			return false
		}
		field := strings.ToLower(strings.Join(m[1:], ""))
		field = strings.ReplaceAll(field, "_", "")
		if field != "temperature" && field != "topp" {
			return false
		}
		if refused[modelID] == nil {
			refused[modelID] = map[string]bool{}
		}
		refused[modelID][field] = true
	}
	changed := false
	if refused[modelID]["temperature"] && inf.Temperature != nil {
		inf.Temperature, changed = nil, true
	}
	if refused[modelID]["topp"] && inf.TopP != nil {
		inf.TopP, changed = nil, true
	}
	return changed
}
