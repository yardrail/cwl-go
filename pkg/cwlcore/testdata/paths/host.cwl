cwlVersion: v1.2
$namespaces:
  ext: "https://example.com/ext#"
class: ext:ExtWorkflow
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
      requirements:
        InlineJavascriptRequirement: {}
      inputs:
        n: int
      outputs:
        next: int
      expression: "$({'next': inputs.n + 1})"
    in:
      n: n
    out: [next]
