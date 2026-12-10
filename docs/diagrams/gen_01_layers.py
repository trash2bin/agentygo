#!/usr/bin/env python3
"""Package layers and the import boundary.

python3 docs/diagrams/gen_01_layers.py
"""
from diagram import BLUE, BLUE_S, GREEN, GREEN_S, GREY, GREY_S, MUTED, PURP, PURP_S, RED_S, Dia, emit


def main():
    # claims and layers follow openspec/specs/kernel-architecture/spec.md
    d = Dia("layers", 920, 800, "agentygo: package layers and the import boundary")

    d.node("consumer", 24, 68, 872, 56, "cli harness · your service · desktop app", "", "#ffffff", GREY_S, 19)
    d.edge("", "", "imports", [(250, 124), (250, 152)], fs=15, label_pos=(266, 138), label_anchor="start")
    d.edge("", "", "implements", [(740, 124), (740, 152)], fs=15, label_pos=(756, 138), label_anchor="start")

    d.frame(24, 152, 588, 624, "MODULE agentygo — the kernel")

    # --- the facade
    d.frame(44, 194, 548, 104, "agent, the facade")
    for x, w, title in ((60, 160, "Service"), (238, 160, "InputGuard"), (416, 160, "Dependencies")):
        d.node(title.lower(), x, 224, w, 48, title, "", BLUE, BLUE_S, 17)
    d.text(60, 288, "NewService(Dependencies) · Start · Attach · Reply · Stop · RegisterFront",
           fs=12.5, color=MUTED)

    # --- ports, injected through Dependencies
    d.frame(646, 152, 250, 548, "YOUR IMPLEMENTATIONS")
    d.edge("", "", "", [(646, 232), (578, 232)])
    impls = [("impl_llm", "llm.Client", "Router, or yours"),
             ("impl_store", "store.*", "Memory / filestore"),
             ("impl_tools", "ToolProvider", "no default: Tools(ref)"),
             ("impl_meter", "meter.Meter", "Noop by default"),
             ("impl_guard", "InputGuard", "no default: yours")]
    for i, (nid, title, sub) in enumerate(impls):
        d.node(nid, 662, 190 + i * 100, 218, 84, title, sub, GREY, GREY_S, 17, 13)

    # --- internal/*: the part the compiler hides from the consumer
    d.frame(44, 322, 296, 276, "internal/*, closed to the outside", "#fdf3f1", RED_S, dashed=True)
    d.node("engine", 60, 348, 264, 168, "internal/agentengine", "", PURP, PURP_S, 18, vtop=True)
    for i, chip in enumerate(["FSM", "loop", "parking", "budget", "attach/resume", "admission"]):
        col, row = i % 2, i // 2
        d.node("ch_" + chip, 72 + col * 124, 380 + row * 42, 116, 38, chip, "", "#ffffff", PURP_S, 13)
    d.node("control", 60, 530, 264, 52, "internal/control", "ask_user", PURP, PURP_S, 17, 13)
    d.edge("", "", "", [(192, 516), (192, 530)])

    d.edge("", "", "constructs", [(180, 298), (180, 322)], fs=13, label_pos=(196, 310), label_anchor="start")

    # --- public packages
    d.frame(396, 322, 192, 356, "public packages")
    pubs = [("store", "store", "Memory / filestore"),
            ("llm", "llm", "Router · openai · nvidia"),
            ("tools", "tools", "ToolProvider · Registry"),
            ("meter", "meter", "Meter · Noop · Memory"),
            ("prompts", "prompts", "texts for the model"),
            ("cache", "cache", "no kernel caller")]
    for i, (nid, title, sub) in enumerate(pubs):
        d.node(nid, 412, 356 + i * 52, 160, 44, title, sub, GREY, GREY_S, 15, 12)

    d.edge("", "", "imports", [(500, 298), (500, 322)], fs=13, label_pos=(516, 310), label_anchor="start")
    d.edge("", "", "uses", [(340, 436), (396, 436)], fs=13, label_pos=(350, 424), label_anchor="start")

    # --- core
    d.node("core", 44, 702, 548, 56, "core", "protocol types and errors · stdlib only, no kernel imports",
           GREEN, GREEN_S, 19, 13)
    d.edge("", "", "", [(200, 598), (200, 702)])
    d.edge("", "", "stands on", [(500, 678), (500, 702)], fs=13, label_pos=(516, 690), label_anchor="start")
    emit(d, "01-layers")


if __name__ == "__main__":
    main()
