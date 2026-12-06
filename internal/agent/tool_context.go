package agent

import "strings"

const shortenedToolOutput = "\n[Tool output shortened; only the beginning is shown.]"

func (w contextWindow) fitToolOutput(instructions, current []Message, tools []Tool, protected map[int]bool) {
	total := estimatePrompt(instructions, tools) + estimateMessages(current)
	defaultBudget := w.inputBudget(w.replyTokens())
	maxInput := w.inputBudget(w.limit / 16)
	if total <= maxInput {
		return
	}

	fixed := total
	var candidates []int
	for index, message := range current {
		if message.Role == "tool" && message.Content != nil && !protected[index] {
			fixed -= estimateText(*message.Content)
			candidates = append(candidates, index)
		}
	}
	if len(candidates) == 0 {
		return
	}
	markerCost := estimateText(shortenedToolOutput)
	target := max(defaultBudget-w.limit/8, fixed+len(candidates)*markerCost)
	if target > maxInput {
		return
	}
	remaining := target - fixed
	for i, index := range candidates {
		text := *current[index].Content
		cost := estimateText(text)
		share := remaining / (len(candidates) - i)
		if cost > share {
			prefix, _ := splitTranscript(strings.TrimSuffix(text, shortenedToolOutput), share-markerCost)
			text = prefix + shortenedToolOutput
			current[index].Content = &text
			cost = estimateText(text)
		}
		remaining -= cost
	}
}
