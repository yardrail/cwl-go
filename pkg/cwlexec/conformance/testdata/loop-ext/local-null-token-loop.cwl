cwlVersion: v1.2
class: Workflow
$namespaces: {cwltool: "http://commonwl.org/cwltool#"}
requirements:
  InlineJavascriptRequirement: {}
inputs:
  token: string?
outputs:
  pages:
    type: {type: array, items: ["null", string]}
    outputSource: fetch/next
steps:
  fetch:
    run:
      class: ExpressionTool
      inputs:
        token: {type: string, default: "first"}
      outputs:
        next: string?
      expression: "${ return {next: inputs.token == 'first' ? 'second' : null}; }"
    in:
      token: token
    out: [next]
    requirements:
      cwltool:Loop:
        loopWhen: $(inputs.token !== null)
        loop:
          token: next
        outputMethod: all
