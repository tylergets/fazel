package build

import (
	"fmt"
	"strings"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
)

type analysisFailure struct{ *starlarkstruct.Struct }

func (*analysisFailure) Type() string { return "AnalysisFailure" }

// Only turn an explicit fail() in a rule implementation into a testable
// failure. Unsupported APIs and loader errors must still fail the build.
func failedAnalysis(l label, err error) (target, error) {
	eval, ok := err.(*starlark.EvalError)
	if !ok || len(eval.CallStack) == 0 || eval.CallStack[len(eval.CallStack)-1].Name != "fail" || !strings.HasPrefix(eval.Msg, "fail: ") {
		return target{}, err
	}
	cause := &analysisFailure{record("AnalysisFailure", starlark.StringDict{
		"label": labelValue{l}, "message": starlark.String("Error in " + eval.Msg),
	})}
	causes := &fileSet{direct: starlark.Tuple{cause}, elementType: cause.Type()}
	info := starlarkstruct.FromStringDict(&provider{key: "AnalysisFailureInfo"}, starlark.StringDict{"causes": causes})
	return target{providers: starlark.StringDict{"AnalysisFailureInfo": info}}, nil
}

// Analysis assertions produce a test executable even when they fail. The
// build succeeds in both cases; the test runner reports the assertion.
func (c *ruleContext) analysisTestScript(result starlark.Value) error {
	if len(c.actions.outputs) != 0 {
		return fmt.Errorf("analysis tests cannot register actions")
	}
	if result == nil {
		return fmt.Errorf("analysis tests must return AnalysisTestResultInfo")
	}
	info := result.(starlark.HasAttrs)
	success, _ := info.Attr("success")
	message, _ := info.Attr("message")
	// Match Bazel's Unix AnalysisTestActionBuilder, including empty lines,
	// shell metacharacters and the absence of a trailing newline.
	var script strings.Builder
	script.WriteString("#!/bin/sh\necho ")
	for _, r := range string(message.(starlark.String)) {
		switch r {
		case '\n':
			script.WriteString("\necho ")
		case '\r', '\u0085', '\u2028', '\u2029':
			script.WriteRune(r)
		default:
			script.WriteByte('\\')
			script.WriteRune(r)
		}
	}
	if success.Truth() {
		script.WriteString("\nexit 0")
	} else {
		script.WriteString("\nexit 1")
	}
	output, err := c.actions.declare(c.actions.owner.name+".sh", "declare_file")
	if err != nil {
		return err
	}
	c.outputs.legacy = output
	act := &action{Text: &textAction{Content: script.String(), executable: true}}
	return c.actions.register(act, starlark.Tuple{output}, "")
}
