package main

import (
	"strings"
)

// A stop word in a title, a quote or a question is not a command.
func isStopCommand(text string) bool {
	if isMediaPauseCommand(text) {
		return true
	}
	t := strings.TrimPrefix(controlPhrase(text), "ну ")
	switch t {
	case "stop talking", "be quiet", "cancel", "never mind",
		"camolci", "camolchi", "zamolchi", "zamolci", "pomolchi", "pomolci",
		"hvatit", "otmena", "tishi", "tiho", "vse", "vsehvatit", "vse stop", "vse hvatit",
		"помолчи", "замолчи", "хватит", "все", "отмена", "тихо",
		"заткнись", "молчи", "тишина", "остановись", "прекрати", "выключись",
		"все помолчи", "все хватит", "все стоп", "хватит говорить", "прекрати говорить",
		"перестань говорить", "хватит уже", "уже хватит", "да замолчи", "да хватит":
		return true
	}
	return false
}

// Use the same wake-word, politeness and playback vocabulary as quick controls.
func isMediaPauseCommand(text string) bool {
	return quickMediaAction(text) == "pause"
}

// shouldHonorEndSession trusts the model's own end_session tool call. It only
// refuses when the model's final text asks the user to repeat or asks a
// follow-up question; otherwise the model decides when the conversation ends.
func shouldHonorEndSession(outputText string) bool {
	t := strings.TrimSpace(strings.ToLower(outputText))
	if t == "" {
		return true
	}
	if strings.Contains(t, "расслышал") || strings.Contains(t, "повторите") || strings.Contains(t, "повтори") {
		return false
	}
	// Only a question at the very end means the model is still asking the user
	// something. A question mark inside a joke or quotation must not keep the
	// session open after the model has decided to end it.
	trimmed := strings.TrimRight(t, " \t\r\n.!…")
	return !strings.HasSuffix(trimmed, "?")
}

func isModelStopConfirmation(outputText string) bool {
	t := strings.ToLower(outputText)
	for _, s := range []string{"замолкаю", "молчу", "отключаюсь", "выключаюсь"} {
		if strings.Contains(t, s) {
			return true
		}
	}
	return false
}

func isSilentOrEmptyOutput(text string) bool {
	t := strings.TrimSpace(strings.ToLower(text))
	t = strings.Trim(t, ".!?,;:- \t\r\n")
	if t == "" {
		return true
	}
	for _, s := range []string{
		"<!-- silence -->", "<no speech>", "<pause>", "{pause}",
		"ничего", "щас", "ща", "секунду", "минуту",
	} {
		if t == s {
			return true
		}
	}
	return t == "silence" || t == "no speech"
}
