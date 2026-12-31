package app

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// maxStepDetail bounds one line of a step's detail. A script a person cannot read
// in full is named as cut, with its size.
const maxStepDetail = 4096

// StepDetail says what a step that waits for a person will do, beyond its kind and
// target: the command, the script, the request, the keys. The effect label is the
// artifact's own word, so it is not enough to decide on. Text is quoted, so what
// an artifact wrote cannot pass for part of the prompt. An input or an output is
// named and its value never shown.
func StepDetail(step workflow.Step) []string {
	var lines []string
	add := func(name, format string, args ...any) {
		text := fmt.Sprintf(format, args...)
		if len(text) > maxStepDetail {
			text = fmt.Sprintf("%s [cut: %d of %d bytes shown]", strings.ToValidUTF8(text[:maxStepDetail], ""), maxStepDetail, len(text))
		}
		lines = append(lines, name+": "+text)
	}
	switch step.Kind {
	case "run_command":
		argv := step.Argv
		if len(argv) == 0 {
			argv = strings.Fields(step.Command)
		}
		add("command", "%q", argv)
	case "exec_script":
		if step.Script == nil {
			break
		}
		words := []string{strconv.Quote(step.Script.Binary)}
		for _, arg := range step.Script.Args {
			words = append(words, refDetail(arg))
		}
		add("command", "[%s]", strings.Join(words, " "))
	case "run_applescript", "run_browser_script":
		if step.Origin != "" {
			add("origin", "%q", step.Origin)
		}
		language := step.Language
		if language == "" && step.Kind == "run_applescript" {
			language = "applescript"
		}
		if language != "" {
			add("language", "%q", language)
		}
		add("script", "%q", step.ScriptText)
	case "http_request":
		if step.HTTP == nil {
			break
		}
		add("request", "%q %q", step.HTTP.Method, step.HTTP.URL)
		names := make([]string, 0, len(step.HTTP.Headers))
		for name, value := range step.HTTP.Headers {
			names = append(names, strconv.Quote(name)+"="+refDetail(value))
		}
		slices.Sort(names)
		if len(names) > 0 {
			add("headers", "%s", strings.Join(names, " "))
		}
		if step.HTTP.Body != nil {
			add("body", "%s", refDetail(*step.HTTP.Body))
		}
	case "key_chord":
		add("keys", "%q", strings.Join(append(slices.Clone(step.Modifiers), step.Key), "+"))
	case "set_value", "type_text":
		add("text", "%s", refDetail(step.Input))
	}
	if step.Root != "" {
		add("folder", "%q", step.Root)
	}
	if len(step.EnvKeys) > 0 {
		add("environment", "%q", step.EnvKeys)
	}
	return lines
}

func refDetail(ref workflow.Ref) string {
	if ref.Source == "literal" {
		return strconv.Quote(ref.Literal.Display())
	}
	return fmt.Sprintf("<%s %q>", ref.Source, ref.Key)
}
