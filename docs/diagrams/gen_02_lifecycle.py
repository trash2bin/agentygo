#!/usr/bin/env python3
"""Session lifecycle: phases and events from internal/agentengine/fsm.go.

python3 docs/diagrams/gen_02_lifecycle.py
"""
from diagram import BLUE, BLUE_S, GREY, GREY_S, LABEL, ORNG, ORNG_S, YELL, YELL_S, Dia, emit


def main():
    # phases, events and store statuses come from the transition table in
    # internal/agentengine/fsm.go; cancel-request is left out: it never changes a phase
    d = Dia("lifecycle", 1240, 552, "session lifecycle: phases in memory, status in the store",
            title_fs=27, arrow=10)
    BOX, SW = 2.4, 2.4

    d.node("none", 40, 210, 160, 104, "none", "not started", "#ffffff", GREY_S, 21, 13.5, sw=SW)
    d.node("active", 296, 210, 160, 104, "active", "loop owns it\nstore: running", BLUE, BLUE_S, 21, 13.5, sw=SW)
    d.node("pausing", 552, 210, 160, 104, "pausing", "pause being fixed\nstore: waiting", YELL, YELL_S, 21, 13.5, sw=SW)
    d.node("paused", 808, 210, 160, 104, "paused", "pause published\nstore: waiting", ORNG, ORNG_S, 21, 13.5, sw=SW)
    d.node("captured", 1064, 210, 160, 104, "captured", "pause claimed\nstore: waiting", ORNG, ORNG_S, 21, 13.5, sw=SW)

    d.edge("", "", "start", [(200, 262), (296, 262)], fs=15, width=BOX, label_pos=(248, 244))
    d.edge("", "", "park", [(456, 262), (552, 262)], fs=15, width=BOX, label_pos=(504, 244))
    d.edge("", "", "publish", [(712, 262), (808, 262)], fs=15, width=BOX, label_pos=(760, 244))
    d.edge("", "", "capture", [(968, 262), (1064, 262)], fs=15, width=BOX, label_pos=(1016, 244))

    # return paths, kept on one channel: the pause is abandoned, released or resumed
    d.edge("", "", "abort-park", [(632, 210), (632, 180), (380, 180), (380, 210)],
           fs=15, width=BOX, label_pos=(506, 168))
    d.edge("", "", "uncapture", [(1144, 210), (1144, 180), (900, 180), (900, 210)],
           fs=15, width=BOX, label_pos=(1022, 168))
    d.edge("", "", "resume", [(1180, 210), (1180, 110), (350, 110), (350, 210)],
           fs=15, width=BOX, label_pos=(765, 98))

    # terminal exits: one event per store status, all four land on the same phase
    for x in (376, 632, 888, 1144):
        d.edge("", "", "", [(x, 314), (x, 430)], width=BOX)
    d.text(390, 374, "succeed · fail · cancel", fs=14, color=LABEL)
    d.text(646, 374, "fail · cancel", fs=14, color=LABEL)
    # paused and captured leave on the same set of events: one label sits between their two exits
    d.text(1016, 374, "cancel · supersede · expire", fs=14, color=LABEL, anchor="middle")

    d.node("done", 40, 430, 1184, 88, "done",
           "terminal · succeeded · failed · cancelled · superseded · expired",
           GREY, GREY_S, 22, 15, sw=SW)
    emit(d, "02-lifecycle")


if __name__ == "__main__":
    main()
