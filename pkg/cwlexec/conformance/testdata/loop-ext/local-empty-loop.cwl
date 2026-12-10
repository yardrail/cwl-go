cwlVersion: v1.2
class: Workflow
$namespaces: {cwltool: "http://commonwl.org/cwltool#"}
requirements:
  InlineJavascriptRequirement: {}
inputs:
  i1: int
outputs:
  o1:
    type: int?
    outputSource: increment/o1
steps:
  increment:
    run:
      class: ExpressionTool
      inputs:
        i1: int
      outputs:
        o1: int
      expression: "$({'o1': inputs.i1 + 1})"
    in:
      i1: i1
    out: [o1]
    requirements:
      cwltool:Loop:
        loopWhen: $(inputs.i1 < 10)
        loop: []
        outputMethod: last
