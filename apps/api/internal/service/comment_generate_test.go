package service

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ahdirmai/jg-smm/apps/api/internal/domain"
)

// capturingLLM is the minimal port.LLMCompleter for prompt-shaping tests: it
// records the user prompt and answers with one line per requested variant.
type capturingLLM struct {
	user   string
	budget int
}

func (c *capturingLLM) Available() bool { return true }

func (c *capturingLLM) Complete(_ context.Context, _, user string, _ float64, maxTokens int) (string, error) {
	c.user = user
	c.budget = maxTokens
	return "satu\ndua", nil
}

// The 1-5 intensity slider and the length setting must each steer the prompt:
// the low end goes gentle, the high end may push the edge, the middle stays
// balanced, and 0 (unset) defaults to the middle.
func TestGenerateIntensityAndLengthShapePrompt(t *testing.T) {
	cases := []struct {
		intensity CommentIntensity
		length    CommentLength
		want      string // substring that must appear in the user prompt
		absent    string // substring that must NOT appear
	}{
		{1, CommentLengthMedium, "gentle and agreeable", "pointed"},
		{2, CommentLengthMedium, "gentle and agreeable", "pointed"},
		{3, CommentLengthMedium, "balanced", "gentle and agreeable"},
		{4, CommentLengthMedium, "pointed", "gentle and agreeable"},
		{5, CommentLengthMedium, "pointed", "gentle and agreeable"},
		// Unset intensity defaults to the balanced middle.
		{0, CommentLengthMedium, "balanced", "gentle and agreeable"},
		{3, CommentLengthAuto, "vary length naturally across candidates", ""},
		{3, CommentLengthShort, "one sentence", "2-3 sentences"},
		{3, CommentLengthLong, "2-3 sentences", "one sentence"},
		// Unset length defaults to medium.
		{3, "", "1-2 sentences", "one sentence"},
	}
	for _, tc := range cases {
		c := &capturingLLM{}
		g := NewCommentGenerator(c, nil, nil)
		if _, err := g.Generate(context.Background(), GenerateInput{
			PostText:  "a post",
			Mode:      CommentModeSupport,
			Count:     2,
			Intensity: tc.intensity,
			Length:    tc.length,
		}); err != nil {
			t.Fatalf("Generate(intensity=%d, length=%q): %v", tc.intensity, tc.length, err)
		}
		if !strings.Contains(c.user, tc.want) {
			t.Errorf("intensity=%d length=%q: prompt missing %q\nprompt: %s", tc.intensity, tc.length, tc.want, c.user)
		}
		if tc.absent != "" && strings.Contains(c.user, tc.absent) {
			t.Errorf("intensity=%d length=%q: prompt must not contain %q\nprompt: %s", tc.intensity, tc.length, tc.absent, c.user)
		}
	}
}

// The default (intensity 0, length unset) must produce the balanced, medium,
// human-like prompt: a caller that sets nothing gets the canonical shape.
func TestGenerateDefaultPromptIsBalancedMediumHumanLike(t *testing.T) {
	c := &capturingLLM{}
	g := NewCommentGenerator(c, nil, nil)
	if _, err := g.Generate(context.Background(), GenerateInput{
		PostText: "a post",
		Mode:     CommentModeSupport,
		Count:    2,
	}); err != nil {
		t.Fatal(err)
	}
	want := "Write 2 distinct comment candidate(s) for the post above. Supportive: you agree with the post and amplify its point. Stay sincere, never sycophantic.\nLength: medium: 1-2 sentences. Rules: sound like a real person typing in a comment section"
	if !strings.Contains(c.user, want) {
		t.Errorf("default prompt drifted from the canonical shape:\n%s", c.user)
	}
	// The Indonesian language line must invite natural, human phrasing.
	if !strings.Contains(c.user, "casual and natural") {
		t.Errorf("prompt missing the human-like language line:\n%s", c.user)
	}
}

func TestGenerateRejectsOutOfRangeIntensity(t *testing.T) {
	g := NewCommentGenerator(&capturingLLM{}, nil, nil)
	for _, bad := range []CommentIntensity{-1, 6} {
		_, err := g.Generate(context.Background(), GenerateInput{
			PostText:  "a post",
			Mode:      CommentModeSupport,
			Count:     1,
			Intensity: bad,
		})
		if !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("intensity %d: want ErrValidation, got %v", bad, err)
		}
	}
}

func TestGenerateRejectsUnknownLength(t *testing.T) {
	g := NewCommentGenerator(&capturingLLM{}, nil, nil)
	_, err := g.Generate(context.Background(), GenerateInput{
		PostText: "a post",
		Mode:     CommentModeSupport,
		Count:    1,
		Length:   "gigantic",
	})
	if !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("want ErrValidation, got %v", err)
	}
}

// The completion budget must scale with the requested variant count: a large
// request (many long variants) can outgrow a flat budget and come back empty
// (finish_reason:length), which the caller would misread as a screening
// failure.
func TestTokenBudgetScalesWithCount(t *testing.T) {
	if tokenBudget(1) >= tokenBudget(10) {
		t.Fatalf("budget must grow with count: count=1 %d, count=10 %d", tokenBudget(1), tokenBudget(10))
	}
	if tokenBudget(10) >= tokenBudget(50) {
		t.Fatalf("budget must grow with count: count=10 %d, count=50 %d", tokenBudget(10), tokenBudget(50))
	}
	// The cap keeps a caller bug (or a future MaxAICommentVariants bump) from
	// asking the gateway for more than it accepts.
	if got := tokenBudget(100000); got != 16000 {
		t.Fatalf("tokenBudget(huge) = %d, want the 16000 cap", got)
	}
}

// fixedLLM answers with an exact string, to drive the output-side guards
// (dash normalisation, denylist, dedupe) that prompt shaping cannot test.
type fixedLLM struct {
	out string
}

func (f *fixedLLM) Available() bool { return true }
func (f *fixedLLM) Complete(_ context.Context, _, _ string, _ float64, _ int) (string, error) {
	return f.out, nil
}

// The generator must not ship em/en dashes, which read as machine-written.
// Two guards cover it: the prompt forbids them, and the parser rewrites any
// that still arrive. This pins both, so a later prompt edit cannot silently
// drop the rule the way the first version of the prompt did.
func TestGeneratePromptForbidsDashes(t *testing.T) {
	c := &capturingLLM{}
	g := NewCommentGenerator(c, nil, nil)
	if _, err := g.Generate(context.Background(), GenerateInput{
		PostText: "a post",
		Mode:     CommentModeSupport,
		Count:    1,
	}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"no em dashes", "no en dashes"} {
		if !strings.Contains(c.user, want) {
			t.Errorf("prompt missing %q:\n%s", want, c.user)
		}
	}
}

// Whatever the model emits, no shipped candidate may contain an em or en dash.
func TestGenerateNormalisesDashesInOutput(t *testing.T) {
	cases := []struct {
		name string
		out  string
		want string
	}{
		// The parenthetical aside the model reaches for becomes a comma.
		{"spaced em dash", "Janjinya banyak, tapi yang paling fake itu “nanti aku improve” — padahal cuma tar.", "Janjinya banyak, tapi yang paling fake itu “nanti aku improve”, padahal cuma tar."},
		{"spaced en dash", "Aku setuju – tapi pelan-pelan aja.", "Aku setuju, tapi pelan-pelan aja."},
		{"bare em dash", "Bagus—serius.", "Bagus, serius."},
		{"numeric range keeps a hyphen", "Sprint 2019—2021 chaos.", "Sprint 2019-2021 chaos."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewCommentGenerator(&fixedLLM{out: tc.out}, nil, nil)
			got, err := g.Generate(context.Background(), GenerateInput{
				PostText: "a post",
				Mode:     CommentModeSupport,
				Count:    1,
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != 1 {
				t.Fatalf("want 1 candidate, got %d: %v", len(got), got)
			}
			if got[0] != tc.want {
				t.Errorf("got  %q\nwant %q", got[0], tc.want)
			}
			if strings.ContainsAny(got[0], "—–") {
				t.Errorf("candidate still contains an em/en dash: %q", got[0])
			}
		})
	}
}

func TestGenerateStyleShapesPrompt(t *testing.T) {
	cases := []struct {
		name   string
		style  CommentStyle
		reply  *ReplyContext
		want   []string
		absent []string
	}{
		{
			name:   "default is comment_only",
			style:  "",
			want:   []string{"text only, do not include any emojis"},
			absent: []string{"include 1-3 random emojis", "emojis only"},
		},
		{
			name:   "explicit comment_only",
			style:  CommentStyleCommentOnly,
			want:   []string{"text only, do not include any emojis"},
			absent: []string{"include 1-3 random emojis", "emojis only"},
		},
		{
			name:   "comment_emoji asks for context-relevant emojis",
			style:  CommentStyleCommentAndEmoji,
			want:   []string{"include 1-3 random emojis", "fit the context and tone"},
			absent: []string{"do not include any emojis", "emojis only"},
		},
		{
			name:   "emoji_only asks for emojis only without sentence length",
			style:  CommentStyleEmojiOnly,
			want:   []string{"emoji-only comment candidate", "emojis only, no words", "relevant to the context"},
			absent: []string{"1-2 sentences", "Write in Bahasa Indonesia"},
		},
		{
			name:   "emoji_only reply references reply target",
			style:  CommentStyleEmojiOnly,
			reply:  &ReplyContext{Handle: "budi", Text: "Mantap banget"},
			want:   []string{"emoji-only reply candidate", "@budi", "Mantap banget", "emojis only, no words"},
			absent: []string{"1-2 sentences"},
		},
		{
			name:   "random mixes text, text+emoji, and emoji-only",
			style:  CommentStyleRandom,
			want:   []string{"randomly mix formats", "text only (no emojis)", "context-relevant emojis", "emojis only"},
			absent: []string{"do not include any emojis"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &capturingLLM{}
			g := NewCommentGenerator(c, nil, nil)
			if _, err := g.Generate(context.Background(), GenerateInput{
				PostText: "a post",
				ReplyTo:  tc.reply,
				Mode:     CommentModeSupport,
				Count:    2,
				Style:    tc.style,
			}); err != nil {
				t.Fatalf("Generate(style=%q): %v", tc.style, err)
			}
			for _, w := range tc.want {
				if !strings.Contains(c.user, w) {
					t.Errorf("style=%q: prompt missing %q\nprompt: %s", tc.style, w, c.user)
				}
			}
			for _, a := range tc.absent {
				if strings.Contains(c.user, a) {
					t.Errorf("style=%q: prompt must not contain %q\nprompt: %s", tc.style, a, c.user)
				}
			}
		})
	}
}

type unavailableLLM struct{}

func (u *unavailableLLM) Available() bool { return false }
func (u *unavailableLLM) Complete(_ context.Context, _, _ string, _ float64, _ int) (string, error) {
	return "", errors.New("should not be called")
}

func TestGenerateFireOnlyProducesFireWithoutLLM(t *testing.T) {
	g := NewCommentGenerator(&unavailableLLM{}, nil, nil)
	got, err := g.Generate(context.Background(), GenerateInput{
		PostText: "a post",
		Mode:     CommentModeSupport,
		Count:    10,
		Style:    CommentStyleFireOnly,
	})
	if err != nil {
		t.Fatalf("Generate(fire_only): %v", err)
	}
	if len(got) != 10 {
		t.Fatalf("want 10 candidates, got %d", len(got))
	}
	for i, s := range got {
		if s != "🔥" && s != "🔥🔥" && s != "🔥🔥🔥" {
			t.Errorf("candidate[%d] = %q, want fire emoji only", i, s)
		}
	}
}

func TestGenerateRejectsUnknownStyle(t *testing.T) {
	g := NewCommentGenerator(&capturingLLM{}, nil, nil)
	_, err := g.Generate(context.Background(), GenerateInput{
		PostText: "a post",
		Mode:     CommentModeSupport,
		Count:    1,
		Style:    "stickers",
	})
	if !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("want ErrValidation, got %v", err)
	}
}

func TestGenerateCustomPromptIncludedAndValidated(t *testing.T) {
	c := &capturingLLM{}
	g := NewCommentGenerator(c, nil, nil)
	if _, err := g.Generate(context.Background(), GenerateInput{
		PostText:     "a post",
		Mode:         CommentModeSupport,
		Count:        1,
		CustomPrompt: "  fokus ke kualitas produknya  ",
	}); err != nil {
		t.Fatalf("Generate with custom prompt: %v", err)
	}
	if !strings.Contains(c.user, "Additional instructions from operator: fokus ke kualitas produknya") {
		t.Errorf("prompt missing custom instructions:\n%s", c.user)
	}

	// Oversized custom prompt is rejected.
	tooLong := strings.Repeat("a", MaxCustomPromptLen+1)
	_, err := g.Generate(context.Background(), GenerateInput{
		PostText:     "a post",
		Mode:         CommentModeSupport,
		Count:        1,
		CustomPrompt: tooLong,
	})
	if !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("oversized custom prompt: want ErrValidation, got %v", err)
	}
}

// Auto length must spell out one length per candidate, in order. Told only
// "vary", the model reliably returned N medium clones.
func TestGenerateAutoLengthPlanPerCandidate(t *testing.T) {
	c := &capturingLLM{}
	g := NewCommentGenerator(c, nil, nil)
	if _, err := g.Generate(context.Background(), GenerateInput{
		PostText: "a post",
		Mode:     CommentModeSupport,
		Count:    3,
		Length:   CommentLengthAuto,
	}); err != nil {
		t.Fatalf("Generate(auto, count=3): %v", err)
	}
	for _, want := range []string{
		"1. short: 3-7 words",
		"2. medium: one sentence, 8-16 words",
		"3. long: 2-3 sentences, 25-45 words",
	} {
		if !strings.Contains(c.user, want) {
			t.Errorf("auto plan missing %q\nprompt: %s", want, c.user)
		}
	}

	// A lone candidate gets medium: a three-word comment reads as an
	// afterthought when it is the only thing posted.
	single := &capturingLLM{}
	if _, err := NewCommentGenerator(single, nil, nil).Generate(context.Background(), GenerateInput{
		PostText: "a post",
		Mode:     CommentModeSupport,
		Count:    1,
		Length:   CommentLengthAuto,
	}); err != nil {
		t.Fatalf("Generate(auto, count=1): %v", err)
	}
	if !strings.Contains(single.user, "1. medium: one sentence") {
		t.Errorf("single auto candidate must be medium:\n%s", single.user)
	}
}

func TestVariedLengths(t *testing.T) {
	cases := []struct {
		name string
		in   []string
		want bool
	}{
		{"all short", []string{"keren bgt", "mantap", "setuju banget"}, false},
		{
			"spans buckets",
			[]string{
				"keren bgt",
				"setuju, hilirisasi lokal yang paling terasa buat petani sekitar",
				strings.Repeat("kata ", 25),
			},
			true,
		},
	}
	for _, tc := range cases {
		if got := variedLengths(tc.in); got != tc.want {
			t.Errorf("%s: variedLengths=%v, want %v", tc.name, got, tc.want)
		}
	}
}

// scriptedLLM answers each call with the next scripted reply, so a test can
// exercise the corrective retry without a live model.
type scriptedLLM struct {
	calls   int
	replies []string
}

func (s *scriptedLLM) Available() bool { return true }

func (s *scriptedLLM) Complete(_ context.Context, _, _ string, _ float64, _ int) (string, error) {
	reply := s.replies[len(s.replies)-1]
	if s.calls < len(s.replies) {
		reply = s.replies[s.calls]
	}
	s.calls++
	return reply, nil
}

// A flat first answer is re-asked once against the plan; the varied second
// answer is what the operator gets.
func TestGenerateAutoRetriesAFlatBatchOnce(t *testing.T) {
	llm := &scriptedLLM{replies: []string{
		"keren bgt\nmantap\nsetuju banget",
		"keren bgt\nsetuju, hilirisasi lokal yang paling terasa buat petani sekitar\n" + strings.Repeat("ini pemikiran yang bagus dan masuk akal sekali. ", 3),
	}}
	g := NewCommentGenerator(llm, nil, nil)
	got, err := g.Generate(context.Background(), GenerateInput{
		PostText: "a post",
		Mode:     CommentModeSupport,
		Count:    3,
		Length:   CommentLengthAuto,
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if llm.calls != 2 {
		t.Fatalf("calls = %d, want 2 (one retry)", llm.calls)
	}
	if !variedLengths(got) {
		t.Errorf("result did not take the varied retry: %v", got)
	}
}
