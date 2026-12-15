#!/usr/bin/env python3
"""Three sessions inside one engine: what is shared and what is per session.

Facts: agent/service.go, internal/agentengine/engine.go, internal/agentengine/parking.go,
store/store.go and openspec/specs/agent-session + session-admission + transport-protocol.
python3 docs/diagrams/gen_03_sessions.py
"""
from diagram import (BLUE, BLUE_S, GREEN, GREEN_S, GREY, GREY_S,
                     ORNG, ORNG_S, PURP, PURP_S, YELL, YELL_S, Dia, emit)


def main():
    d = Dia("sessions", 1240, 880, "three sessions in one kernel: shared state vs per-session state",
            title_fs=27, arrow=10)
    BOX, SW = 2.2, 2.2

    d.frame(24, 80, 1192, 776, "MODULE agentygo — one process")
    d.frame(44, 120, 260, 500, "ONE PER PROCESS", fs=12)

    # --- one per process: dependencies go into Service, Service builds one Engine
    d.node("deps", 58, 160, 232, 84, "Dependencies",
           "llm.Router · Tools(ref)\nstores+Index · Guard · Meter · Loop",
           GREY, GREY_S, 17, 12, sw=SW)
    d.node("service", 58, 268, 232, 88, "agent.Service",
           "RegisterFront · Start · Attach\nReply · Stop · State · Active", BLUE, BLUE_S, 17, 12, sw=SW)
    d.edge("", "", "NewService(deps)", [(174, 244), (174, 268)],
           fs=12.5, label_pos=(196, 256), label_anchor="start", width=BOX)
    d.node("engine", 58, 380, 232, 228, "agentengine.Engine", "", PURP, PURP_S, 17, vtop=True, sw=SW)
    d.node("ch_mu", 70, 426, 208, 40, "mu · sessions map[id]", "", "#ffffff", PURP_S, 12.5, sw=SW)
    d.node("ch_user", 70, 470, 208, 40, "byConversation", "1 active per conversation", "#ffffff", PURP_S, 12.5, 11, sw=SW)
    d.node("ch_fronts", 70, 514, 208, 40, "fronts{}", "registered front ids", "#ffffff", PURP_S, 12.5, 11, sw=SW)
    d.node("ch_adm", 70, 558, 208, 40, "admission chan", "default 100 · process-wide", "#ffffff", PURP_S, 12.5, 11, sw=SW)
    d.edge("", "", "", [(174, 356), (174, 380)], width=BOX)
    d.edge("", "", "", [(174, 620), (174, 690)], width=BOX)

    # --- per-session state; front ids are process-wide, one front may own several sessions
    d.frame(322, 120, 878, 520, "PER-SESSION STATE ×3", fs=12)
    d.node("front_ab", 330, 156, 570, 60, "front A", "registered front id",
           "#ffffff", GREY_S, 16, 12, sw=SW)
    d.node("front_c", 930, 156, 270, 60, "front B", "registered front id",
           "#ffffff", GREY_S, 16, 12, sw=SW)
    sessions = [
        ("a", "running", "alice", "conv 7f1", True, "", "loop goroutine", "slot held"),
        ("b", "waiting", "bob", "conv 2c9", False, "nil after park · reloaded on resume",
         "no goroutine", "slot released"),
        ("c", "running", "carol", "conv 91d", True, "", "loop goroutine", "slot held"),
    ]
    for i, (sid, phase, user, conv, running, history, work, note) in enumerate(sessions):
        x = 330 + i * 300
        head_fill, head_stroke = (BLUE, BLUE_S) if running else (ORNG, ORNG_S)
        work_fill, work_stroke = (GREEN, GREEN_S) if running else (YELL, YELL_S)

        d.node("sess_" + sid, x, 240, 270, 390, "session " + sid,
               "%s · %s · %s" % (phase, user, conv), head_fill, head_stroke, 18, 12.5,
               vtop=True, sw=SW)
        d.node(sid + "_ctx", x + 14, 308, 242, 42, "ctx + cancel", "", "#ffffff", GREY_S, 13, sw=SW)
        d.node(sid + "_events", x + 14, 358, 242, 42, "events chan (256)", "", "#ffffff", GREY_S, 13, sw=SW)
        d.node(sid + "_mu", x + 14, 408, 242, 42, "mu · phase · budget", "", "#ffffff", GREY_S, 13, sw=SW)
        d.node(sid + "_hist", x + 14, 458, 242, 42, "history []Message", history,
               "#ffffff", GREY_S, 13, 11, sw=SW)
        d.node(sid + "_tools", x + 14, 508, 242, 42, "toolSet (Registry)",
               "control + Discover · per-tool rate", "#ffffff", GREY_S, 13, 11, sw=SW)
        d.node(sid + "_work", x + 14, 558, 242, 48, work, note, work_fill, work_stroke, 13, 11.5, sw=SW)

        # the kernel creates the channel and hands it to the front; events flow back
        d.edge("", "", "Events" if i == 0 else "", [(x + 135, 240), (x + 135, 216)],
               fs=12.5, label_pos=(x + 155, 228) if i == 0 else None,
               label_anchor="start", width=BOX)
        d.edge("", "", "CommitTurn · AppendUsage" if i == 0 else "",
               [(x + 135, 630), (x + 135, 690)],
               fs=12.5, label_pos=(x + 150, 662) if i == 0 else None,
               label_anchor="start", width=BOX)

    d.edge("", "", "Attach", [(1180, 690), (1180, 640)],
           fs=12.5, label_pos=(1162, 666), label_anchor="end", width=BOX)

    # --- shared store
    d.node("store", 44, 690, 1152, 144, "store — injected interfaces, used by all", "",
           GREEN, GREEN_S, 18, vtop=True, sw=SW)
    for nid, title, sub, x, w in (
        ("st_conv", "ConversationStore", "dialogues outlive sessions", 60, 270),
        ("st_state", "SessionStore", "CommitTurn · LoadHistory/LoadContext", 350, 270),
        ("st_usage", "UsageSink", "attempts · tool usage", 640, 270),
        ("st_plan", "PlanResolver", "budget per user", 930, 250),
    ):
        d.node(nid, x, 740, w, 76, title, sub, "#ffffff", GREEN_S, 14, 11.5, sw=SW)

    emit(d, "03-sessions")


if __name__ == "__main__":
    main()
