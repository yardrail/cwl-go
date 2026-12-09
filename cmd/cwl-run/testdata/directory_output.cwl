cwlVersion: v1.2
class: CommandLineTool
baseCommand: [sh, -c]
arguments: ["mkdir d && echo hello > d/f"]
inputs: []
outputs:
  d:
    type: Directory
    outputBinding:
      glob: d
