cwlVersion: v1.2
$namespaces:
  cwltool: "http://commonwl.org/cwltool#"
$graph:
  - id: main
    class: Workflow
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
        run: "#increment"
        in:
          n: n
        out: [next]
        requirements:
          cwltool:Loop:
            loopWhen: $(inputs.n < 10)
            loop:
              n: next
  - id: increment
    class: ExpressionTool
    requirements:
      InlineJavascriptRequirement: {}
    inputs:
      n: int
    outputs:
      next: int
    expression: "$({'next': inputs.n + 1})"
