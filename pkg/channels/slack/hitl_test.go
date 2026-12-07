package slack

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/klaus-gateway/pkg/channels"
)

func TestChooseChoiceRender(t *testing.T) {
	shortN := func(n int) []string {
		s := make([]string, n)
		for i := range s {
			s[i] = "x"
		}
		return s
	}
	// choiceLabelWidgetMax runes of a 2-byte rune: over the byte limit but at
	// the rune limit, so it must still render as a widget (rune-counted, not bytes).
	atRuneCap := strings.Repeat("é", choiceLabelWidgetMax)
	overRuneCap := strings.Repeat("é", choiceLabelWidgetMax+1)

	for _, tc := range []struct {
		name string
		q    channels.HitlQuestion
		want choiceRender
	}{
		{"no choices", channels.HitlQuestion{}, renderText},
		{"single short", channels.HitlQuestion{Choices: []string{"a"}}, renderWidget},
		{"multi flag does not change mode", channels.HitlQuestion{Choices: []string{"a"}, Multiple: true}, renderWidget},
		{"at option cap", channels.HitlQuestion{Choices: shortN(maxChoiceOptions)}, renderWidget},
		{"over option cap", channels.HitlQuestion{Choices: shortN(maxChoiceOptions + 1)}, renderText},
		{"label at rune cap", channels.HitlQuestion{Choices: []string{atRuneCap}}, renderWidget},
		{"label over rune cap", channels.HitlQuestion{Choices: []string{overRuneCap}}, renderSection},
		{"long label wins over short peers", channels.HitlQuestion{Choices: []string{"a", overRuneCap}}, renderSection},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, chooseChoiceRender(tc.q))
		})
	}
}

func TestFormRenderable(t *testing.T) {
	q := func(multiple bool, choices ...string) channels.HitlQuestion {
		return channels.HitlQuestion{Question: "q?", Multiple: multiple, Choices: choices}
	}
	longLabel := strings.Repeat("a", choiceLabelWidgetMax+1)
	manyChoices := make([]string, maxChoiceOptions+1)
	for i := range manyChoices {
		manyChoices[i] = "x"
	}
	manyQuestions := make([]channels.HitlQuestion, maxFormQuestions+1)
	for i := range manyQuestions {
		manyQuestions[i] = q(false, "a", "b")
	}

	for _, tc := range []struct {
		name string
		qs   []channels.HitlQuestion
		want bool
	}{
		{"two widgetable questions", []channels.HitlQuestion{q(false, "a", "b"), q(true, "c", "d")}, true},
		{"single question is not a form", []channels.HitlQuestion{q(false, "a", "b")}, false},
		{"a free-text question is a text input of the form", []channels.HitlQuestion{q(false, "a", "b"), q(false)}, true},
		{"free-text questions alone make a form", []channels.HitlQuestion{q(false), q(false)}, true},
		{"an over-long label blocks the form", []channels.HitlQuestion{q(false, "a"), q(false, longLabel)}, false},
		{"an over-count question blocks the form", []channels.HitlQuestion{q(false, "a", "b"), q(false, manyChoices...)}, false},
		{"too many questions falls back to text", manyQuestions, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &channels.HitlPrompt{ToolName: channels.AskUserToolName, Questions: tc.qs}
			require.Equal(t, tc.want, formRenderable(p))
		})
	}
}

func askUserPrompt(multiple bool, choices ...string) *channels.HitlPrompt {
	return &channels.HitlPrompt{
		ToolName:  channels.AskUserToolName,
		Questions: []channels.HitlQuestion{{Question: "q?", Multiple: multiple, Choices: choices}},
	}
}

func TestDecisionFromText_AskUserSingle(t *testing.T) {
	d := decisionFromText(askUserPrompt(false, "A", "B"), "Health check")
	require.NotNil(t, d)
	require.Equal(t, channels.DecisionApprove, d.Type)
	require.Equal(t, [][]string{{"Health check"}}, d.AskUserAnswers)
}

func TestDecisionFromText_AskUserMultiSelect(t *testing.T) {
	d := decisionFromText(askUserPrompt(true, "Auth", "Caching", "Logging"), "Auth, Caching")
	require.Equal(t, [][]string{{"Auth", "Caching"}}, d.AskUserAnswers)
}

func TestDecisionFromText_AskUserMultiQuestion(t *testing.T) {
	p := &channels.HitlPrompt{
		ToolName: channels.AskUserToolName,
		Questions: []channels.HitlQuestion{
			{Question: "db?"},
			{Question: "features?", Multiple: true},
		},
	}
	d := decisionFromText(p, "PostgreSQL\nAuth, Caching")
	require.Equal(t, [][]string{{"PostgreSQL"}, {"Auth", "Caching"}}, d.AskUserAnswers)
}

func TestDecisionFromText_GenericApproveDeny(t *testing.T) {
	generic := &channels.HitlPrompt{ToolName: "delete_file"}

	require.Equal(t, channels.DecisionApprove, decisionFromText(generic, "yes").Type)
	require.Equal(t, channels.DecisionReject, decisionFromText(generic, "no").Type)

	// Ambiguous text never silently approves a side-effecting tool.
	amb := decisionFromText(generic, "maybe later")
	require.Equal(t, channels.DecisionReject, amb.Type)
	require.Equal(t, "maybe later", amb.RejectionReason)
}

func TestDecisionFromText_URLElicitation(t *testing.T) {
	elicitation := &channels.HitlPrompt{URLElicitation: &channels.HitlURLElicitation{ID: "sign-in-1", Server: "github", URL: "https://gateway.example/s"}}

	for _, text := range []string{"done", "I've signed in to github, continue", "what next?"} {
		require.Equal(t, channels.DecisionApprove, decisionFromText(elicitation, text).Type, text)
	}
	for _, text := range []string{"no", "cancel", "Not now", "not now"} {
		require.Equal(t, channels.DecisionReject, decisionFromText(elicitation, text).Type, text)
	}
}

func TestDecisionFromText_NilPromptIsPlainText(t *testing.T) {
	require.Nil(t, decisionFromText(nil, "anything"))
}

func TestBuildButtonDecision_Choice(t *testing.T) {
	prompt := askUserPrompt(false, "Investigate", "Health check")
	act := hitlAction{kind: hitlChoice, choice: choiceValue{Choice: 1}}

	decision, resume := buildButtonDecision(act, prompt)
	require.Equal(t, channels.DecisionApprove, decision.Type)
	require.Equal(t, [][]string{{"Health check"}}, decision.AskUserAnswers)
	require.Equal(t, "Health check", resume)
}

func TestBuildButtonDecision_Submit(t *testing.T) {
	prompt := askUserPrompt(true, "Auth", "Logging", "Caching")
	act := hitlAction{kind: hitlSubmit, choices: []int{0, 2}}

	decision, resume := buildButtonDecision(act, prompt)
	require.Equal(t, channels.DecisionApprove, decision.Type)
	require.Equal(t, [][]string{{"Auth", "Caching"}}, decision.AskUserAnswers)
	require.Equal(t, "Auth, Caching", resume)
}

func TestBuildButtonDecision_SubmitForm(t *testing.T) {
	prompt := &channels.HitlPrompt{
		ToolName: channels.AskUserToolName,
		Questions: []channels.HitlQuestion{
			{Question: "Database?", Choices: []string{"PostgreSQL", "MySQL"}},
			{Question: "Features?", Multiple: true, Choices: []string{"Auth", "Logging", "Caching"}},
		},
	}
	act := hitlAction{kind: hitlSubmit, answers: map[int][]int{0: {1}, 1: {0, 2}}}

	decision, resume := buildButtonDecision(act, prompt)
	require.Equal(t, channels.DecisionApprove, decision.Type)
	require.Equal(t, [][]string{{"MySQL"}, {"Auth", "Caching"}}, decision.AskUserAnswers)
	require.Equal(t, "MySQL; Auth, Caching", resume)
}

// A form question without choices takes its typed text as its answer; one left
// empty is an empty slot, not a blocked Submit.
func TestBuildButtonDecision_SubmitFormWithText(t *testing.T) {
	prompt := &channels.HitlPrompt{
		ToolName: channels.AskUserToolName,
		Questions: []channels.HitlQuestion{
			{Question: "Database?", Choices: []string{"PostgreSQL", "MySQL"}},
			{Question: "Why?"},
			{Question: "Anything else?"},
		},
	}
	act := hitlAction{kind: hitlSubmit, answers: map[int][]int{0: {1}}, texts: map[int]string{1: "It is what we run"}}

	require.Empty(t, submitIncompleteNudge(prompt, act))
	require.Equal(t, formIncompleteNudge, submitIncompleteNudge(prompt, hitlAction{kind: hitlSubmit, texts: act.texts}),
		"a question with choices stays required next to a typed answer")
	decision, resume := buildButtonDecision(act, prompt)
	require.Equal(t, [][]string{{"MySQL"}, {"It is what we run"}, {}}, decision.AskUserAnswers)
	require.Equal(t, "MySQL; It is what we run; ", resume)
}

// A form of questions without choices needs one typed answer: a Submit with
// every text input empty is nudged instead of resuming with nothing.
func TestSubmitIncompleteNudge_BlankTextForm(t *testing.T) {
	prompt := &channels.HitlPrompt{
		ToolName:  channels.AskUserToolName,
		Questions: []channels.HitlQuestion{{Question: "Why?"}, {Question: "Anything else?"}},
	}
	require.Equal(t, formBlankNudge, submitIncompleteNudge(prompt, hitlAction{kind: hitlSubmit}))
	require.Empty(t, submitIncompleteNudge(prompt, hitlAction{kind: hitlSubmit, texts: map[int]string{1: "no"}}))
}

// A long typed answer is cut within the section limit, and never through an
// escape it needed.
func TestQuestionAnsweredBlocks_LongAnswerCutBeforeEscape(t *testing.T) {
	form := &channels.HitlPrompt{
		ToolName:  channels.AskUserToolName,
		Questions: []channels.HitlQuestion{{Question: "Logs?"}, {Question: "Anything else?"}},
	}
	long := strings.Repeat("&", slackSectionTextMax)
	_, blocks := questionAnsweredBlocks(form, [][]string{{long}, {}}, "U1", time.Now())
	text := blocks[0].(map[string]any)[bkText].(map[string]any)[bkText].(string)
	require.LessOrEqual(t, utf8.RuneCountInString(text), slackSectionTextMax)
	require.True(t, strings.HasSuffix(text, "&amp;…"), "cut after a whole escape: %q", text[len(text)-12:])
}

// An answered question keeps its question and names the answer, who gave it
// and when; a form keeps each question with its answer under it and names who
// answered. Question and answer text is escaped.
func TestQuestionAnsweredBlocks(t *testing.T) {
	at := time.Date(2026, 9, 23, 21, 43, 0, 0, time.UTC)
	when := fmt.Sprintf("<!date^%d^{time}|21:43 UTC>", at.Unix())
	text := func(b any) string {
		t.Helper()
		m := b.(map[string]any)
		if m[bkType] == bkContext {
			return m[bkElements].([]any)[0].(map[string]any)[bkText].(string)
		}
		return m[bkText].(map[string]any)[bkText].(string)
	}

	single := askUserPrompt(true, "gazelle", "graveler")
	single.Questions[0].Question = "Which <cluster>?"
	line, blocks := questionAnsweredBlocks(single, [][]string{{"gazelle", "graveler"}}, "U1", at)
	require.Equal(t, "gazelle, graveler · answered by <@U1> · "+when, line)
	require.Len(t, blocks, 2)
	require.Equal(t, "*Which &lt;cluster&gt;?*", text(blocks[0]))
	require.Equal(t, line, text(blocks[1]))

	form := &channels.HitlPrompt{
		ToolName: channels.AskUserToolName,
		Questions: []channels.HitlQuestion{
			{Question: "Database?", Choices: []string{"PostgreSQL", "MySQL"}},
			{Question: "Features?", Multiple: true, Choices: []string{"Auth", "Logging"}},
		},
	}
	line, blocks = questionAnsweredBlocks(form, [][]string{{"MySQL"}, {"Auth", "Logging"}}, "U1", at)
	require.Equal(t, "Answered by <@U1> · "+when, line)
	require.Len(t, blocks, 3)
	require.Equal(t, "*Database?*\nMySQL", text(blocks[0]))
	require.Equal(t, "*Features?*\nAuth, Logging", text(blocks[1]))
	require.Equal(t, line, text(blocks[2]))

	// A typed reply to a form gives one line per question; a missing line is
	// shown, not left blank.
	_, blocks = questionAnsweredBlocks(form, [][]string{{"MySQL"}, {}}, "U1", at)
	require.Equal(t, "*Features?*\nNo answer", text(blocks[1]))

	// A pasted log as a typed answer: the line stays within Slack's cap, so
	// the rewrite is not refused and the controls do not stay live.
	line, _ = questionAnsweredBlocks(single, [][]string{{strings.Repeat("x", 5000)}}, "U1", at)
	require.LessOrEqual(t, utf8.RuneCountInString(line), slackSectionTextMax)
	require.True(t, strings.HasSuffix(line, " · answered by <@U1> · "+when), "the cut is in the answer, not in who and when")
}

func TestBuildButtonDecision_ApproveDeny(t *testing.T) {
	approve, _ := buildButtonDecision(hitlAction{kind: hitlApprove}, nil)
	require.Equal(t, channels.DecisionApprove, approve.Type)

	deny, _ := buildButtonDecision(hitlAction{kind: hitlDeny}, nil)
	require.Equal(t, channels.DecisionReject, deny.Type)
}

func TestChoiceValueRoundTrip(t *testing.T) {
	v := encodeChoiceValue("1700.0001", "task-1", "", 3)
	got, ok := decodeChoiceValue(v)
	require.True(t, ok)
	require.Equal(t, choiceValue{Thread: "1700.0001", Choice: 3, Task: "task-1"}, got)

	_, ok = decodeChoiceValue("not json")
	require.False(t, ok)
}

// A Block Kit approval prompt that Slack rejects falls back to a plain-text
// prompt: the pending task is already stored, so a thread with no visible
// prompt strands it (nothing tells the user a reply would resume it).
func TestPostHitlPrompt_FallsBackToTextOnBlockKitFailure(t *testing.T) {
	var mu sync.Mutex
	var plainTexts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(string(body), `"blocks"`) {
			_, _ = w.Write([]byte(`{"ok":false,"error":"invalid_blocks"}`))
			return
		}
		// postMessage sends form-encoded params (Block Kit posts send JSON).
		values, _ := url.ParseQuery(string(body))
		mu.Lock()
		plainTexts = append(plainTexts, values.Get("text"))
		mu.Unlock()
		_, _ = w.Write([]byte(`{"ok":true,"ts":"1.2"}`))
	}))
	t.Cleanup(srv.Close)

	a := &Adapter{
		APIBase: srv.URL,
		Secrets: Secrets{BotToken: "test-bot-token"}, //nolint:gosec
		Logger:  slog.New(slog.DiscardHandler),
	}
	a.gw = newMemoryRecorder()

	// Generic tool approval: Approve/Deny buttons fail, plain text lands.
	err := a.postHitlPrompt(t.Context(), a.apiClient(), "C1", "T1", "U1", &channels.OutboundDelta{
		Content: "Run kubectl delete?",
		Prompt:  &channels.HitlPrompt{StatusText: "Run kubectl delete?"},
	})
	require.NoError(t, err)

	// Single-select ask_user: choice buttons fail, text rendering lands.
	err = a.postHitlPrompt(t.Context(), a.apiClient(), "C1", "T1", "U1", &channels.OutboundDelta{
		Prompt: askUserPrompt(false, "yes", "no"),
	})
	require.NoError(t, err)

	// Multi-question form: the form post fails, text rendering lands.
	err = a.postHitlPrompt(t.Context(), a.apiClient(), "C1", "T1", "U1", &channels.OutboundDelta{
		Prompt: &channels.HitlPrompt{
			ToolName: channels.AskUserToolName,
			Questions: []channels.HitlQuestion{
				{Question: "Database?", Choices: []string{"PostgreSQL", "MySQL"}},
				{Question: "Cache?", Choices: []string{"Redis", "None"}},
			},
		},
	})
	require.NoError(t, err)

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, plainTexts, 3)
	require.Contains(t, plainTexts[0], "Run kubectl delete?")
	require.Contains(t, plainTexts[0], "approve")
	require.Contains(t, plainTexts[1], "Reply in this thread")
	require.Contains(t, plainTexts[2], "Database?")
	require.Contains(t, plainTexts[2], "one line per question")
}

// Only an approval hands its calls to the resumed turn; a denial, an ask_user
// answer and a fresh turn hand none.
func TestApprovedCalls(t *testing.T) {
	tools := []channels.HitlTool{{ID: "a1", CallID: "c1", Name: "call_tool"}}
	approval := &interruptedTask{Prompt: &channels.HitlPrompt{ToolName: "call_tool", Tools: tools}}
	question := &interruptedTask{Prompt: &channels.HitlPrompt{ToolName: channels.AskUserToolName}}
	approve := &channels.HitlDecision{Type: channels.DecisionApprove}
	reject := &channels.HitlDecision{Type: channels.DecisionReject}

	require.Equal(t, tools, approvedCalls(approval, approve))
	require.Nil(t, approvedCalls(approval, reject))
	require.Nil(t, approvedCalls(approval, nil), "a typed follow-up without a decision")
	require.Nil(t, approvedCalls(question, approve))
	require.Nil(t, approvedCalls(nil, approve))
}

// The card names the calls by their plain titles, muster's call_tool
// unwrapped. Its body is the status's own text (StatusText), not the delta's
// Content, which falls back to the tool names; the runtime's default hint lines
// are left out and the agent's own lines kept, escaped.
func TestApprovalCard(t *testing.T) {
	capi := channels.HitlTool{Name: "call_tool", Args: map[string]any{"name": "x_capi_list_clusters", "arguments": map[string]any{}}}
	withText := func(text string, tools ...channels.HitlTool) *channels.HitlPrompt {
		return &channels.HitlPrompt{ToolName: tools[0].Name, Tools: tools, StatusText: text}
	}
	const adkHint = "Please approve or reject the tool call call_tool() by responding with a FunctionResponse with an expected ToolConfirmation payload."

	require.Equal(t, "*Approval required* · Capi list clusters", approvalCard(withText(adkHint, capi), adkHint))
	require.Equal(t, "*Approval required* · Capi list clusters", approvalCard(withText("", capi), "call_tool"),
		"a status without text: the Content fallback is not shown")
	require.Equal(t, "*Approval required* · Capi list clusters\nRestart &lt;!here&gt; now",
		approvalCard(withText("Restart <!here> now", capi), "Restart <!here> now"))
	require.Equal(t, "*Approval required* · Capi list clusters\nThis lists every cluster.",
		approvalCard(withText(adkHint+"\nThis lists every cluster.", capi), ""), "only the default hint lines go")

	two := withText(adkHint+"\n"+strings.Replace(adkHint, "call_tool()", "kube_delete()", 1), capi, channels.HitlTool{Name: "kube_delete"})
	require.Equal(t, "*Approval required* · Capi list clusters, Kube delete", approvalCard(two, ""))

	require.Equal(t, "*Approval required*\nrun it?", approvalCard(nil, "run it?"), "a prompt without structure keeps its text")
}

func TestApprovalDecisionLine(t *testing.T) {
	at := time.Date(2026, 9, 23, 16, 30, 0, 0, time.UTC)
	require.Equal(t, fmt.Sprintf("Approved by <@U1> · <!date^%d^{time}|16:30 UTC>", at.Unix()), approvalDecisionLine(hitlApprove, "U1", at))
	require.Equal(t, fmt.Sprintf("Denied by <@U1> · <!date^%d^{time}|16:30 UTC>", at.Unix()), approvalDecisionLine(hitlDeny, "U1", at))
	require.Empty(t, approvalDecisionLine(hitlSubmit, "U1", at), "a question's answer keeps its own echo")
}

// The card: the section, who may decide, and two plain verbs — one primary,
// one danger — carrying the routing value.
func TestPostApprovalPrompt_Card(t *testing.T) {
	var got []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		_, _ = w.Write([]byte(`{"ok":true,"ts":"1.2"}`))
	}))
	t.Cleanup(srv.Close)

	client := &slackAPIClient{botToken: "t", baseURL: srv.URL}
	_, err := client.postApprovalPrompt(t.Context(), "C1", "T1", "task-1", "", "*Approval required* · Capi list clusters", "U1")
	require.NoError(t, err)

	var payload map[string]any
	require.NoError(t, json.Unmarshal(got, &payload))
	require.Equal(t, "*Approval required* · Capi list clusters", payload["text"])
	blocks := payload["blocks"].([]any)
	require.Len(t, blocks, 3)
	block := func(i int) map[string]any { return blocks[i].(map[string]any) }
	require.Equal(t, "section", block(0)["type"])
	require.Equal(t, "context", block(1)["type"])
	require.Equal(t, "<@U1> or the people they allowed can decide",
		block(1)["elements"].([]any)[0].(map[string]any)["text"])
	buttons := block(2)["elements"].([]any)
	require.Len(t, buttons, 2, "no Ask a question: the runtime drops a rejection's reason")
	for i, want := range []struct{ label, style, action string }{
		{"Approve", "primary", hitlApprove},
		{"Deny", "danger", hitlDeny},
	} {
		b := buttons[i].(map[string]any)
		require.Equal(t, want.label, b["text"].(map[string]any)["text"])
		style, _ := b["style"].(string)
		require.Equal(t, want.style, style)
		require.Equal(t, want.action, b["action_id"])
		require.Equal(t, hitlValue{Thread: "T1", Task: "task-1"}, decodeHitlValue(b["value"].(string)))
	}
}

// A click that finds its task gone keeps an approval card's section, read from
// the clicked message, and puts the note where the buttons were; a prompt
// without a leading section becomes the note alone.
func TestRetirePrompt(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		got = nil
		_ = json.Unmarshal(raw, &got)
		_, _ = w.Write([]byte(`{"ok":true,"ts":"1.2"}`))
	}))
	t.Cleanup(srv.Close)
	client := &slackAPIClient{botToken: "t", baseURL: srv.URL}

	section := map[string]any{"type": "section", "text": map[string]any{"type": "mrkdwn", "text": "*Approval required* · Capi list clusters"}}
	choice := map[string]any{"type": "section", "text": map[string]any{"type": "mrkdwn", "text": "a long choice"}, "accessory": map[string]any{"type": "button"}}
	card := []map[string]any{section, choice, {"type": "actions"}}
	act := hitlAction{kind: hitlApprove, sections: promptSections(card)}
	require.NoError(t, retirePrompt(t.Context(), client, "C1", "1.0", act, promptAnsweredNotice))
	require.Equal(t, promptAnsweredNotice, got["text"])
	blocks := got["blocks"].([]any)
	require.Len(t, blocks, 2)
	require.Equal(t, "*Approval required* · Capi list clusters", blocks[0].(map[string]any)["text"].(map[string]any)["text"])
	require.Equal(t, "context", blocks[1].(map[string]any)["type"])

	require.Empty(t, promptSections([]map[string]any{{"type": "actions"}}), "no text section")
	require.NoError(t, retirePrompt(t.Context(), client, "C1", "1.0", hitlAction{kind: hitlSubmit}, promptAnsweredNotice))
	require.Equal(t, promptAnsweredNotice, got["text"])
	require.Empty(t, got["blocks"])
}

// A question prompt's message is recorded on its pending task, and a typed
// answer rewrites that message the way a click does, so the controls do not
// stay live on an answered question.
func TestTypedAnswerRewritesTheQuestion(t *testing.T) {
	var mu sync.Mutex
	var updates []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/chat.update" {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			updates = append(updates, body)
			mu.Unlock()
		}
		_, _ = w.Write([]byte(`{"ok":true,"ts":"555.000"}`))
	}))
	t.Cleanup(srv.Close)
	a := &Adapter{APIBase: srv.URL, Secrets: Secrets{BotToken: "t"}, Logger: slog.New(slog.DiscardHandler)}

	prompt := askUserPrompt(false, "gazelle", "graveler")
	storeTask(t, a, "T1", &interruptedTask{TaskID: "task-1", Prompt: prompt, Channel: "C1"})
	require.NoError(t, a.postHitlPrompt(t.Context(), a.apiClient(), "C1", "T1", "U1", &channels.OutboundDelta{TaskID: "task-1", Prompt: prompt}))
	task := takeTask(t, a, "C1", "T1")
	require.Equal(t, "555.000", task.PromptTS, "the posted question is recorded on its task")

	a.markPromptDecided(t.Context(), "C1", task, decisionFromText(prompt, "graveler"), "U1")
	mu.Lock()
	require.Len(t, updates, 1)
	require.Equal(t, "555.000", updates[0]["ts"])
	require.True(t, strings.HasPrefix(updates[0]["text"].(string), "graveler · answered by <@U1> · "))
	mu.Unlock()
}

// An approval card's message is recorded on its pending task too, and a typed
// approve or deny rewrites the card the way a click does: the section stays,
// the buttons go, and the line names who decided. A reply that is not an
// approve word denies, so the card says denied. A card without a structured
// prompt has no decision to name, so it says who answered.
func TestTypedDecisionRewritesTheApprovalCard(t *testing.T) {
	var mu sync.Mutex
	var updates []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/chat.update" {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			updates = append(updates, body)
			mu.Unlock()
		}
		_, _ = w.Write([]byte(`{"ok":true,"ts":"556.000"}`))
	}))
	t.Cleanup(srv.Close)
	a := &Adapter{APIBase: srv.URL, Secrets: Secrets{BotToken: "t"}, Logger: slog.New(slog.DiscardHandler)}
	a.gw = newMemoryRecorder()
	only := func(t *testing.T) map[string]any {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		require.Len(t, updates, 1)
		return updates[0]
	}

	structured := &channels.HitlPrompt{ToolName: "kube_delete", StatusText: "Delete the pod?"}
	for _, tc := range []struct {
		name, reply, line string
		prompt            *channels.HitlPrompt
	}{
		{"approve", "approve", "Approved by <@U1> · ", structured},
		{"deny", "deny", "Denied by <@U1> · ", structured},
		{"free text denies", "not this one, use staging", "Denied by <@U1> · ", structured},
		{"no structured prompt", "go ahead", "Answered by <@U1> · ", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			updates = nil
			mu.Unlock()
			storeTask(t, a, "T1", &interruptedTask{TaskID: "task-2", Prompt: tc.prompt, PromptText: "Delete the pod?", Channel: "C1"})
			require.NoError(t, a.postHitlPrompt(t.Context(), a.apiClient(), "C1", "T1", "U1", &channels.OutboundDelta{TaskID: "task-2", Prompt: tc.prompt, Content: "Delete the pod?"}))
			task := takeTask(t, a, "C1", "T1")
			require.Equal(t, "556.000", task.PromptTS, "the posted card is recorded on its task")

			a.markPromptDecided(t.Context(), "C1", task, decisionFromText(tc.prompt, tc.reply), "U1")
			update := only(t)
			require.Equal(t, "556.000", update["ts"])
			require.True(t, strings.HasPrefix(update["text"].(string), tc.line), update["text"])
			blocks := update["blocks"].([]any)
			require.Len(t, blocks, 2, "the section and the decision line; no buttons")
			require.Contains(t, blocks[0].(map[string]any)["text"].(map[string]any)["text"], "Delete the pod?", "the card keeps its section")
		})
	}
}
