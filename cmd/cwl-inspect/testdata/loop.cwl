cwlVersion: v1.2
class: Workflow
$namespaces:
  cwltool: "http://commonwl.org/cwltool#"
requirements:
  InlineJavascriptRequirement: {}
inputs:
  start: int
outputs:
  count:
    type: int[]
    outputSource: increment/next
steps:
  increment:
    run:
      class: ExpressionTool
      inputs:
        n: int
      outputs:
        next: int
      expression: "$({'next': inputs.n + 1})"
    in:
      n: start
    out: [next]
    requirements:
      cwltool:Loop:
        loopWhen: $(inputs.n < 10)
        loop:
          n:
            loopSource: next
            default: 0
        outputMethod: all
