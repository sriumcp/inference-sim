# Layer 7 basis: the model graph

Growth rule (DESIGN_R4 §2.2): an entry is added only with (1) a source or compiled-code citation showing the existing basis cannot represent the behaviour, (2) a test at this layer, (3) a row here. A residual alone is never a reason.

Layer 7 is the catalog's derived graph, substrate/catalog/models/<m>/graph.yaml, read through substrate/contracts/spec/model.Graph; its schema is the catalog's. The layered model adds nothing to it yet. An entry here records any graph field the layered model needs that the schema lacks.

| Basis element | Kind | Citation | Test |
|---|---|---|---|
| model.Graph (catalog schema) | graph | substrate/contracts/spec/model | catalog validators |
