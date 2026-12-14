cwlVersion: v1.2
class: Workflow
$namespaces:
  cwltool: "http://commonwl.org/cwltool#"
requirements:
  InlineJavascriptRequirement: {}
inputs:
  n: int
outputs:
  out:
    type: int
    outputSource: iter/next
steps:
  iter:
    run:
      class: ExpressionTool
      inputs:
        n: int
      outputs:
        next: int
      expression: "$({'next': inputs.n + 1})"
    in:
      n: n
    out: [next]
    requirements:
      cwltool:Loop:
        loopWhen: $(inputs.n < 10)
        loop:
          n: next
