cwlVersion: v1.2
class: Workflow
requirements:
  SubworkflowFeatureRequirement: {}
inputs:
  n: int
outputs:
  out:
    type: int
    outputSource: outer/out
steps:
  outer:
    run: host.cwl
    in:
      n: n
    out: [out]
