# cwltool:Loop extension tests

The `.cwl` documents and `.yml` job orders in this directory are copied
unchanged from [cwltool](https://github.com/common-workflow-language/cwltool)'s
[`tests/loop-ext`](https://github.com/common-workflow-language/cwltool/tree/9e08ffe5c7a378d854ef82d931ab7dceea53a93c/tests/loop-ext)
at commit `9e08ffe5c7a378d854ef82d931ab7dceea53a93c`. cwltool is licensed under
the Apache License, Version 2.0; a copy is in [`LICENSE.txt`](LICENSE.txt).

cwltool drives these documents from pytest functions
(`tests/test_loop_ext.py`), not from a cwltest manifest.
`conformance_tests.yaml` transcribes those functions, with their expected
outputs, into cwltest's manifest format so the in-process driver can run them
(`TestInProcessLoopExtension`). The manifest is original to this repository;
comments in it record where it departs from the pytest functions and why.

Documents named `local-*` are not in cwltool's suite. They were added here to
cover behaviour it does not; one that is adapted from a cwltool document says so
in a comment at its top.
