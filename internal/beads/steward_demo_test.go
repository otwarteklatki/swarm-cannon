package beads

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/otwarteklatki/swarm-cannon/internal/domain"
)

// TestStewardDemoOnBeadComments: the visual demo an engineer gives is kept
// on the bead in the comment that carried it, an implementation report or
// an answer to feedback, and the latest one is the demo in force. An answer
// without a demo is written exactly as before.
func TestStewardDemoOnBeadComments(t *testing.T) {
	first := &domain.Demo{Steps: []domain.DemoStep{{Open: "/chat.html", LookFor: "twelve actions"}}}
	second := &domain.Demo{Steps: []domain.DemoStep{{Open: "/chat.html", Do: "Open More.", LookFor: "Translate."}}, Notes: "seeded"}
	answers := []domain.Response{{ItemID: "visual-r1-demo", Action: domain.ActionFixed, Rationale: "steps below"}}

	bodyOf := func(msg any) string {
		t.Helper()
		body, err := EncodeMessage(msg)
		require.NoError(t, err)
		return body
	}
	plain := bodyOf(answers)
	assert.Equal(t, plain, bodyOf(domain.ResponseSet{Responses: answers}), "no demo, the shape every run wrote")
	assert.NotContains(t, plain, `"demo"`)
	withDemo := bodyOf(domain.ResponseSet{Responses: answers, Demo: second})
	assert.Contains(t, withDemo, "Responses: 1 item (1 fixed), with a 1-step visual demo\n")

	msgs := ParseMessages([]Comment{
		{ID: "1", IssueID: "sc-1", Author: "sc:eng-sc-1-r1", Text: bodyOf(domain.ImplReport{Summary: "grouped", Demo: first})},
		{ID: "2", IssueID: "sc-1", Author: "sc:eng-sc-1-r2", Text: withDemo},
		{ID: "3", IssueID: "sc-1", Author: "sc:eng-sc-1-r3", Text: plain},
	})
	require.Len(t, msgs, 3)
	for _, m := range msgs {
		require.NoError(t, m.Err)
	}
	got, ok := msgs[1].Responses()
	require.True(t, ok, "an answer with a demo still decodes to the list")
	assert.Equal(t, answers, got)
	assert.Equal(t, first, msgs[0].Demo())
	assert.Equal(t, second, msgs[1].Demo())
	assert.Nil(t, msgs[2].Demo())
	assert.Equal(t, second, LatestDemo(msgs), "the latest non-empty demo is in force")
	assert.Equal(t, first, LatestDemo(msgs[:1]))
	assert.Nil(t, LatestDemo(msgs[2:]))
}
