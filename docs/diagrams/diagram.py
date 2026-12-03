"""Shared primitives for diagram generators: one figure per gen_*.py script.

Each script writes a .drawio (editable) and .svg (README) into this directory.
Coordinates are manual; only edge ends snap to box borders. Python3 only.
"""
import html
import os

OUT = os.path.dirname(os.path.abspath(__file__))

FONT = "-apple-system, 'Helvetica Neue', Helvetica, Arial, sans-serif"
MONO = "'JetBrains Mono', Menlo, Consolas, monospace"

INK = "#1f2328"
MUTED = "#5f6773"
LABEL = "#4a5158"
RULE = "#c9d1d9"

BLUE, BLUE_S = "#dbe8fb", "#4a7ebb"
PURP, PURP_S = "#e8ddf2", "#8257a8"
GREEN, GREEN_S = "#dcefdc", "#4e8a4e"
ORNG, ORNG_S = "#ffe9d1", "#c07a1a"
YELL, YELL_S = "#fff6cf", "#b3901d"
RED, RED_S = "#fbdcd9", "#b04a40"
GREY, GREY_S = "#f2f3f5", "#9aa0a6"


class Dia:
    def __init__(self, name, w, h, title, subtitle="", title_fs=23, arrow=7):
        self.name, self.w, self.h = name, w, h
        self.title, self.subtitle = title, subtitle
        self.title_fs, self.arrow = title_fs, arrow
        self.nodes, self.edges, self.frames, self.texts, self.lines = [], [], [], [], []

    # ---------------------------------------------------------------- spec
    def node(self, nid, x, y, w, h, title, sub="", fill="#ffffff", stroke=GREY_S,
             tfs=16, sfs=12.5, vtop=False, sw=1.5):
        self.nodes.append(dict(id=nid, x=x, y=y, w=w, h=h, title=title, sub=sub,
                               fill=fill, stroke=stroke, tfs=tfs, sfs=sfs, vtop=vtop, sw=sw))

    def frame(self, x, y, w, h, label="", fill="none", stroke=RULE, dashed=False, fs=13):
        self.frames.append(dict(x=x, y=y, w=w, h=h, label=label, fill=fill,
                                stroke=stroke, dashed=dashed, fs=fs))

    def text(self, x, y, body, fs=13, color=INK, anchor="start", bold=False, mono=False):
        self.texts.append(dict(x=x, y=y, body=body, fs=fs, color=color, anchor=anchor,
                               bold=bold, mono=mono))

    def line(self, x1, y1, x2, y2, color=RULE, dash=False, width=1.2):
        self.lines.append(dict(p=[(x1, y1), (x2, y2)], color=color, dash=dash, width=width))

    def edge(self, f, t, label="", points=(), fs=12, dash=False, color="#57606a",
             label_pos=None, label_anchor="middle", width=1.5):
        self.edges.append(dict(f=f, t=t, label=label, points=list(points), fs=fs, dash=dash,
                               color=color, label_pos=label_pos, anchor=label_anchor, width=width))

    # ---------------------------------------------------------------- geometry
    def by_id(self, nid):
        for n in self.nodes:
            if n["id"] == nid:
                return n
        raise KeyError(nid)

    def path(self, e):
        pts = [(float(p[0]), float(p[1])) for p in e["points"]]
        if not pts:
            a, b = self.by_id(e["f"]), self.by_id(e["t"])
            return [(a["x"] + a["w"], a["y"] + a["h"] / 2), (b["x"], b["y"] + b["h"] / 2)]
        if e["f"]:
            a = self.by_id(e["f"])
            pts[0] = snap(a, pts[0])
        if e["t"]:
            b = self.by_id(e["t"])
            pts[-1] = snap(b, pts[-1])
        return pts

    # ---------------------------------------------------------------- drawio
    def drawio(self):
        cells = ['        <mxCell id="0"/>', '        <mxCell id="1" parent="0"/>']
        for i, f in enumerate(self.frames):
            style = ("rounded=0;whiteSpace=wrap;html=1;fillColor=%s;strokeColor=%s;"
                     "verticalAlign=top;align=left;spacingLeft=14;spacingTop=8;fontSize=%d;"
                     "fontColor=%s;dashed=%d;" % (f["fill"], f["stroke"], f["fs"], MUTED,
                                                   1 if f["dashed"] else 0))
            cells.append(self.cell("f%d" % i, esc(f["label"]), style, f["x"], f["y"], f["w"], f["h"]))
        for n in self.nodes:
            style = ("rounded=1;whiteSpace=wrap;html=1;arcSize=6;fillColor=%s;strokeColor=%s;strokeWidth=%g;"
                     "align=center;verticalAlign=%s;spacingTop=%d;fontSize=%d;fontColor=%s;"
                     % (n["fill"], n["stroke"], n["sw"], "top" if n["vtop"] else "middle",
                        8 if n["vtop"] else 0, n["tfs"], INK))
            cells.append(self.cell(sid(n["id"]), esc(label(n)), style, n["x"], n["y"], n["w"], n["h"]))
        for i, e in enumerate(self.edges):
            pts = self.path(e)
            style = ("edgeStyle=orthogonalEdgeStyle;rounded=0;html=1;endArrow=block;endFill=1;"
                     "strokeColor=%s;strokeWidth=%g;fontSize=%d;fontColor=%s;dashed=%d;"
                     "labelBackgroundColor=#ffffff;"
                     % (e["color"], e["width"], e["fs"], MUTED, 1 if e["dash"] else 0))
            if e["f"] and e["t"]:
                head = (f'        <mxCell id="e{i}" value="{esc(e["label"])}" style="{style}" '
                        f'edge="1" parent="1" source="{e["f"]}" target="{e["t"]}">\n'
                        f'          <mxGeometry relative="1" as="geometry">\n')
                mid = "".join('            <mxPoint x="%d" y="%d"/>\n' % (p[0], p[1]) for p in pts[1:-1])
                mid = ('            <Array as="points">\n' + mid + '            </Array>\n') if mid else ""
                cells.append(head + mid + '          </mxGeometry>\n        </mxCell>')
            else:
                cells.append(f'        <mxCell id="e{i}" value="{esc(e["label"])}" style="{style}" '
                             f'edge="1" parent="1">\n          <mxGeometry relative="1" as="geometry">\n'
                             f'            <mxPoint x="{pts[0][0]}" y="{pts[0][1]}" as="sourcePoint"/>\n'
                             f'            <mxPoint x="{pts[-1][0]}" y="{pts[-1][1]}" as="targetPoint"/>\n'
                             + ('            <Array as="points">\n' + "".join(
                                 '              <mxPoint x="%d" y="%d"/>\n' % (p[0], p[1])
                                 for p in pts[1:-1]) + '            </Array>\n' if len(pts) > 2 else "")
                             + '          </mxGeometry>\n        </mxCell>')
        for i, ln in enumerate(self.lines):
            cells.append(f'        <mxCell id="l{i}" style="endArrow=none;html=1;'
                         f'strokeColor={ln["color"]};strokeWidth={ln["width"]};dashed={1 if ln["dash"] else 0};" '
                         f'edge="1" parent="1">\n          <mxGeometry relative="1" as="geometry">\n'
                         f'            <mxPoint x="{ln["p"][0][0]}" y="{ln["p"][0][1]}" as="sourcePoint"/>\n'
                         f'            <mxPoint x="{ln["p"][1][0]}" y="{ln["p"][1][1]}" as="targetPoint"/>\n'
                         f'          </mxGeometry>\n        </mxCell>')
        anchors = {"start": "left", "middle": "center", "end": "right"}
        for i, t in enumerate(self.texts):
            w = max(10, int(len(t["body"]) * t["fs"] * 0.55))
            style = (f'text;html=1;whiteSpace=nowrap;align={anchors.get(t["anchor"], "left")};'
                     f'verticalAlign=middle;fontSize={t["fs"]};'
                     f'fontColor={t["color"]};fontStyle={1 if t["bold"] else 0};resizable=0;')
            cells.append(f'        <mxCell id="t{i}" value="{esc(t["body"])}" style="{style}" '
                         f'vertex="1" parent="1">\n          <mxGeometry x="{t["x"]}" y="{t["y"]-t["fs"]}" '
                         f'width="{w}" height="{t["fs"]*2}" as="geometry"/>\n        </mxCell>')
        return (f'<mxfile host="app.diagrams.net" type="device">\n'
                f'  <diagram id="{self.name}" name="{self.name}">\n'
                f'    <mxGraphModel dx="1100" dy="800" grid="1" gridSize="10" guides="1" tooltips="1" '
                f'connect="1" arrows="1" fold="1" page="1" pageScale="1" pageWidth="{self.w}" '
                f'pageHeight="{self.h}" math="0" shadow="0">\n      <root>\n'
                + "\n".join(cells) + '\n      </root>\n    </mxGraphModel>\n  </diagram>\n</mxfile>\n')

    @staticmethod
    def cell(cid, value, style, x, y, w, h):
        return (f'        <mxCell id="{cid}" value="{value}" style="{style}" vertex="1" parent="1">\n'
                f'          <mxGeometry x="{x}" y="{y}" width="{w}" height="{h}" as="geometry"/>\n'
                f'        </mxCell>')

    # ---------------------------------------------------------------- svg
    def svg(self):
        out = [f'<svg xmlns="http://www.w3.org/2000/svg" width="{self.w}" height="{self.h}" '
               f'viewBox="0 0 {self.w} {self.h}" font-family="{FONT}">',
               f'<rect width="{self.w}" height="{self.h}" fill="#ffffff"/>',
               f'<text x="48" y="52" font-size="{self.title_fs}" font-weight="700" fill="#111418">'
               f'{html.escape(self.title)}</text>']
        if self.subtitle:
            out.append(f'<text x="48" y="80" font-size="14" fill="{MUTED}">'
                       f'{html.escape(self.subtitle)}</text>')
        for f in self.frames:
            dash = ' stroke-dasharray="6 5"' if f["dashed"] else ""
            fill = f["fill"] if f["fill"] != "none" else "#ffffff"
            out.append(f'<rect x="{f["x"]}" y="{f["y"]}" width="{f["w"]}" height="{f["h"]}" rx="10" '
                       f'fill="{fill}" stroke="{f["stroke"]}"{dash}/>')
            if f["label"]:
                out.append(f'<text x="{f["x"]+16}" y="{f["y"]+24}" font-size="{f["fs"]}" fill="{MUTED}" '
                           f'letter-spacing="0.4">{html.escape(f["label"])}</text>')
        for ln in self.lines:
            (x1, y1), (x2, y2) = ln["p"]
            dash = ' stroke-dasharray="6 5"' if ln["dash"] else ""
            out.append(f'<line x1="{x1}" y1="{y1}" x2="{x2}" y2="{y2}" stroke="{ln["color"]}" '
                       f'stroke-width="{ln["width"]}"{dash}/>')
        for e in self.edges:
            pts = self.path(e)
            d = " ".join(("M" if i == 0 else "L") + f"{p[0]},{p[1]}" for i, p in enumerate(pts))
            dash = ' stroke-dasharray="6 5"' if e["dash"] else ""
            out.append(f'<path d="{d}" fill="none" stroke="{e["color"]}" stroke-width="{e["width"]}"{dash} '
                       f'marker-end="url(#ar-{e["color"].lstrip("#")})"/>')
            if e["label"]:
                self.edge_label(out, e, pts)
        for n in self.nodes:
            out.append(f'<rect x="{n["x"]}" y="{n["y"]}" width="{n["w"]}" height="{n["h"]}" rx="7" '
                       f'fill="{n["fill"]}" stroke="{n["stroke"]}" stroke-width="{n["sw"]}"/>')
            lines = [("title", n["title"])] + [("sub", s) for s in n["sub"].split("\n") if s]
            heights = [n["tfs"] * 1.35] + [n["sfs"] * 1.45] * (len(lines) - 1)
            anchor_y = n["y"] + n["tfs"] + 10 if n["vtop"] else n["y"] + n["h"] / 2 - sum(heights) / 2 + n["tfs"] * 1.02
            top = anchor_y
            y = top
            for kind, body in lines:
                if kind == "title":
                    out.append(f'<text x="{n["x"]+n["w"]/2}" y="{y}" font-size="{n["tfs"]}" '
                               f'font-weight="600" fill="#111418" text-anchor="middle">'
                               f'{html.escape(body)}</text>')
                    y += heights[0]
                else:
                    out.append(f'<text x="{n["x"]+n["w"]/2}" y="{y}" font-size="{n["sfs"]}" '
                               f'fill="#3c434d" text-anchor="middle">{html.escape(body)}</text>')
                    y += n["sfs"] * 1.45
        for t in self.texts:
            weight = ' font-weight="600"' if t["bold"] else ""
            fam = MONO if t["mono"] else FONT
            for j, line_ in enumerate(t["body"].split("\n")):
                out.append(f'<text x="{t["x"]}" y="{t["y"] + j*t["fs"]*1.5}" font-size="{t["fs"]}" '
                           f'fill="{t["color"]}" text-anchor="{t["anchor"]}"{weight} '
                           f'font-family="{fam}">{html.escape(line_)}</text>')
        colors = sorted({e["color"].lstrip("#") for e in self.edges})
        out.append("<defs>")
        for c in colors:
            out.append(f'<marker id="ar-{c}" viewBox="0 0 12 12" refX="10.5" refY="6" '
                       f'markerWidth="{self.arrow}" markerHeight="{self.arrow}" orient="auto-start-reverse">'
                       f'<path d="M 1 1.5 L 11 6 L 1 10.5 z" fill="#{c}"/></marker>')
        out.append("</defs>\n</svg>")
        return "\n".join(out) + "\n"

    def edge_label(self, out, e, pts):
        lines = e["label"].split("\n")
        if e["label_pos"]:
            px, py = e["label_pos"]
        else:
            px, py = mid(pts)
        lh = e["fs"] * 1.3
        top = py - (len(lines) - 1) * lh / 2
        anchor = e["anchor"]
        for j, body in enumerate(lines):
            w = len(body) * e["fs"] * 0.55 + 10
            x = px if anchor == "middle" else (px - 2 if anchor == "start" else px - w + 4)
            out.append(f'<rect x="{x}" y="{top + j*lh - e["fs"]*0.95}" width="{w}" height="{e["fs"]*1.3}" '
                       f'fill="#ffffff" opacity="0.95"/>')
            out.append(f'<text x="{px}" y="{top + j*lh}" font-size="{e["fs"]}" fill="{LABEL}" '
                       f'text-anchor="{anchor}">{html.escape(body)}</text>')


def snap(box, point):
    x, y = point
    right, bottom = box["x"] + box["w"], box["y"] + box["h"]
    if x <= box["x"]:
        return (box["x"], y)
    if x >= right:
        return (right, y)
    if y <= box["y"]:
        return (x, box["y"])
    if y >= bottom:
        return (x, bottom)
    # strictly inside: leave through the nearest side
    if x - box["x"] <= right - x:
        return (box["x"], y)
    return (right, y)


def label(n):
    return n["title"] if not n["sub"] else n["title"] + "\n" + n["sub"]


def sid(nid):
    # mxCell ids: keep them attribute-safe, chips are named after features
    return "".join(c if (c.isalnum() or c == "_") else "-" for c in nid)


def esc(text):
    # a literal <br> would break the XML attribute, &#10; survives as a newline
    return html.escape(text).replace("\n", "&#10;")


def mid(pts):
    segs, total = [], 0.0
    for a, b in zip(pts, pts[1:]):
        d = abs(a[0] - b[0]) + abs(a[1] - b[1])
        segs.append((a, b, d))
        total += d
    acc = 0.0
    for a, b, d in segs:
        if d and acc + d >= total / 2:
            k = (total / 2 - acc) / d
            return (a[0] + (b[0] - a[0]) * k, a[1] + (b[1] - a[1]) * k)
        acc += d
    return pts[len(pts) // 2]


def emit(d, slug):
    os.makedirs(OUT, exist_ok=True)
    open(os.path.join(OUT, slug + ".drawio"), "w").write(d.drawio())
    open(os.path.join(OUT, slug + ".svg"), "w").write(d.svg())
    print("wrote", slug, d.w, d.h)
