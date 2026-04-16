import { useState, useEffect, useCallback, useRef } from "react";

const C = {
  bg: "#05051A",
  surface: "#0A0A2E",
  card: "#10103A",
  border: "#1A1A5A",
  m2g: "#00FF88",
  g2g: "#FF2D95",
  rdg: "#00CCFF",
  cav: "#FFD600",
  text: "#EEEEFF",
  muted: "#7777BB",
  dim: "#444488",
  add: "#00FF88",
  del: "#FF3355",
  get: "#00CCFF",
  white: "#FFFFFF",
  glow: (c, a = 0.4) => `${c}${Math.round(a * 255).toString(16).padStart(2, "0")}`,
};

const F = `'JetBrains Mono','Fira Code',monospace`;
const FD = `'Outfit','Poppins',sans-serif`;

const GRP = { 1: "org:acme", 2: "team:eng", 3: "team:plat", 4: "team:sec" };
const GS = { 1: "acme", 2: "eng", 3: "plat", 4: "sec" };

const INIT = { m2g: {}, g2g: {}, rdg: {}, cav: {} };

const offSteps = [
  { t: "Empty indices", d: "Offline builder acquires snapshot at ZedToken T₀. Changelog buffer starts. All indices empty.", ch: [], s: INIT },
  { t: "Ingest M2G direct edges", d: "Stream ReadRelationships for user→group tuples. M2G stores only direct memberships — no transitive expansion.", ch: [
    { op: "SET", idx: "M2G", k: "alice → acme" },
    { op: "SET", idx: "M2G", k: "bob → acme, eng" },
    { op: "SET", idx: "M2G", k: "charlie → acme, eng" },
  ], s: { m2g: { alice: [1], bob: [1,2], charlie: [1,2] }, g2g: {}, rdg: {}, cav: {} }},
  { t: "Ingest G2G containment", d: "Group→group edges: team:platform contains team:eng. G2G forward bitmap records this.", ch: [
    { op: "SET", idx: "G2G", k: "plat → {eng}" },
  ], s: { m2g: { alice: [1], bob: [1,2], charlie: [1,2] }, g2g: { 3: [2] }, rdg: {}, cav: {} }},
  { t: "G2G transitive closure", d: "Fixed-point: for each parent, bitmap.Or(child's G2G). eng has no children, so closure completes in one pass with no change.", ch: [
    { op: "NOP", idx: "G2G", k: "plat → {eng} (stable)" },
  ], s: { m2g: { alice: [1], bob: [1,2], charlie: [1,2] }, g2g: { 3: [2] }, rdg: {}, cav: {} }},
  { t: "Build RDG from G2G", d: "Reverse each G2G edge: if plat contains eng, then RDG[eng] = {plat}. RDG answers 'who are my ancestors?'", ch: [
    { op: "SET", idx: "RDG", k: "eng → {plat}" },
  ], s: { m2g: { alice: [1], bob: [1,2], charlie: [1,2] }, g2g: { 3: [2] }, rdg: { 2: [3] }, cav: {} }},
  { t: "Attach caveat params", d: "Eve joins eng with a time_window caveat. M2G gets her direct edge, CAVEAT_PARAM stores the CEL condition.", ch: [
    { op: "SET", idx: "M2G", k: "eve → eng" },
    { op: "SET", idx: "CAV", k: "eve:eng → time_window" },
  ], s: { m2g: { alice: [1], bob: [1,2], charlie: [1,2], eve: [2] }, g2g: { 3: [2] }, rdg: { 2: [3] }, cav: { "eve→eng": "time_window{9–18}" } }},
  { t: "Apply changelog delta (T₀→T₁)", d: "Dave joined eng during the build. Buffer drained, delta applied with same incremental logic.", ch: [
    { op: "SET", idx: "M2G", k: "dave → eng" },
  ], s: { m2g: { alice: [1], bob: [1,2], charlie: [1,2], eve: [2], dave: [2] }, g2g: { 3: [2] }, rdg: { 2: [3] }, cav: { "eve→eng": "time_window{9–18}" } }},
  { t: "Atomic Redis swap", d: "MULTI/EXEC: RENAME all shadow keys to live. IncrementalUpdater starts from T₁. Index is serving.", ch: [
    { op: "SWAP", idx: "REDIS", k: "shadow → live (all keys)" },
  ], s: { m2g: { alice: [1], bob: [1,2], charlie: [1,2], eve: [2], dave: [2] }, g2g: { 3: [2] }, rdg: { 2: [3] }, cav: { "eve→eng": "time_window{9–18}" } }},
];

const liveSteps = [
  { t: "Baseline from offline build", d: "Indices are live. IncrementalUpdater watches changelog from T₁.", ch: [], s: offSteps[7].s },
  { t: "frank joins team:eng", d: "User→group TOUCH. Only M2G changes — add frank's direct edge. G2G and RDG untouched.", ch: [
    { op: "SET", idx: "M2G", k: "frank → eng" },
  ], s: { ...offSteps[7].s, m2g: { ...offSteps[7].s.m2g, frank: [2] } }},
  { t: "charlie leaves team:eng", d: "User→group DELETE. Remove eng from charlie's M2G. His acme membership stays.", ch: [
    { op: "DEL", idx: "M2G", k: "charlie: {acme,eng} → {acme}" },
  ], s: { ...offSteps[7].s, m2g: { alice: [1], bob: [1,2], charlie: [1], eve: [2], dave: [2], frank: [2] }, }},
  { t: "platform nests security", d: "Group→group TOUCH. G2G and RDG both update. M2G is direct-only so no user bitmaps touched — huge win.", ch: [
    { op: "SET", idx: "G2G", k: "plat → {eng, sec}" },
    { op: "SET", idx: "RDG", k: "sec → {plat}" },
  ], s: { m2g: { alice: [1], bob: [1,2], charlie: [1], eve: [2], dave: [2], frank: [2] }, g2g: { 3: [2,4] }, rdg: { 2: [3], 4: [3] }, cav: { "eve→eng": "time_window{9–18}" } }},
  { t: "grace joins security + caveat", d: "TOUCH with geo_fence caveat. M2G gets direct edge, CAVEAT_PARAM stores the condition.", ch: [
    { op: "SET", idx: "M2G", k: "grace → sec" },
    { op: "SET", idx: "CAV", k: "grace:sec → geo_fence" },
  ], s: { m2g: { alice: [1], bob: [1,2], charlie: [1], eve: [2], dave: [2], frank: [2], grace: [4] }, g2g: { 3: [2,4] }, rdg: { 2: [3], 4: [3] }, cav: { "eve→eng": "time_window{9–18}", "grace→sec": "geo_fence{US,CA}" } }},
];

const checkSteps = [
  { t: "Query: is bob in team:platform?", d: "Permission engine encounters viewer@team:platform#member. Calls ResolveGroupMembership(bob, platform).",
    ch: [{ op: "GET", idx: "QUERY", k: "bob ∈ team:platform?" }],
    s: liveSteps[4].s, hl: { m2g: ["bob"], rdg: [], g2g: [], nodes: ["bob","plat"] } },
  { t: "Step 1 — Read M2G[bob]", d: "Redis GET m2g:users:bob → roaring bitmap {1,2}. Bob's direct groups: org:acme(1), team:eng(2). M2G is direct-only.",
    ch: [{ op: "GET", idx: "M2G", k: "bob → {acme, eng}" }],
    s: liveSteps[4].s, hl: { m2g: ["bob"], rdg: [], g2g: [], nodes: ["bob","acme","eng"] } },
  { t: "Step 2 — Read RDG for each direct group", d: "For each group in {acme, eng}: RDG[acme] = {} (no ancestors). RDG[eng] = {plat}. Expanded set = {acme, eng, plat} = {1,2,3}.",
    ch: [{ op: "GET", idx: "RDG", k: "acme → {}" }, { op: "GET", idx: "RDG", k: "eng → {plat}" }],
    s: liveSteps[4].s, hl: { m2g: ["bob"], rdg: [2], g2g: [], nodes: ["bob","eng","plat"] } },
  { t: "Step 3 — bitmap.Contains(target)", d: "target = platform(3). Expanded set {1,2,3}.Contains(3) → TRUE. Bob is a transitive member of team:platform via eng→RDG→plat.",
    ch: [{ op: "HIT", idx: "RESULT", k: "3 ∈ {1,2,3} → ✓ MEMBER" }],
    s: liveSteps[4].s, hl: { m2g: ["bob"], rdg: [2], g2g: [3], nodes: ["bob","eng","plat"] } },
  { t: "Step 4 — Caveat eval (eve example)", d: "eve: M2G={eng(2)}, RDG[eng]={plat(3)} → member. But CAVEAT_PARAM[eve→eng] = time_window. CEL: hour ∈ [9,18)? All caveats on the path must pass.",
    ch: [{ op: "GET", idx: "CAV", k: "eve→eng: time_window → CEL" }],
    s: liveSteps[4].s, hl: { m2g: ["eve"], rdg: [2], g2g: [], cav: ["eve→eng"], nodes: ["eve","eng","plat"] } },
];

function MainGraph({ s, hl, step }) {
  const hlNodes = new Set(hl?.nodes || []);
  const hlM2g = new Set(hl?.m2g || []);
  const hlRdg = new Set(hl?.rdg || []);
  const hlG2g = new Set(hl?.g2g || []);

  const groups = [
    { id: 1, k: "acme", l: "org:acme", x: 310, y: 48, c: C.cav },
    { id: 3, k: "plat", l: "team:platform", x: 200, y: 148, c: C.g2g },
    { id: 2, k: "eng", l: "team:eng", x: 120, y: 258, c: C.m2g },
    { id: 4, k: "sec", l: "team:security", x: 310, y: 258, c: C.rdg },
  ];

  const users = Object.keys(s.m2g);
  const uColors = { alice: "#E040FB", bob: "#FFE44D", charlie: "#FF5577", eve: "#00E5FF", dave: "#76FF03", frank: "#FF9100", grace: "#CE93D8" };
  const uPositions = {};
  users.forEach((u, i) => {
    uPositions[u] = { x: 480 + (i % 2) * 90, y: 38 + Math.floor(i / 2) * 58 };
  });

  const gMap = {};
  groups.forEach(g => gMap[g.id] = g);

  return (
    <svg viewBox="0 0 660 330" style={{ width: "100%", display: "block" }}>
      <defs>
        <filter id="glow-m2g"><feGaussianBlur stdDeviation="3" result="b"/><feMerge><feMergeNode in="b"/><feMergeNode in="SourceGraphic"/></feMerge></filter>
        <filter id="glow-g2g"><feGaussianBlur stdDeviation="3" result="b"/><feMerge><feMergeNode in="b"/><feMergeNode in="SourceGraphic"/></feMerge></filter>
        <filter id="glow-rdg"><feGaussianBlur stdDeviation="3" result="b"/><feMerge><feMergeNode in="b"/><feMergeNode in="SourceGraphic"/></feMerge></filter>
        <marker id="ah-g2g" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="7" markerHeight="7" orient="auto"><path d="M1 1L9 5L1 9" fill="none" stroke={C.g2g} strokeWidth="2"/></marker>
        <marker id="ah-rdg" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="7" markerHeight="7" orient="auto"><path d="M1 1L9 5L1 9" fill="none" stroke={C.rdg} strokeWidth="2"/></marker>
        <marker id="ah-m2g" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="6" markerHeight="6" orient="auto"><path d="M1 2L8 5L1 8" fill="none" stroke={C.m2g} strokeWidth="1.5"/></marker>
      </defs>

      {Object.entries(s.g2g).map(([pid, kids]) =>
        kids.map(kid => {
          const p = gMap[Number(pid)], ch = gMap[kid];
          if (!p || !ch) return null;
          const lit = hlG2g.has(Number(pid));
          return <line key={`g${pid}-${kid}`}
            x1={p.x} y1={p.y + 22} x2={ch.x} y2={ch.y - 10}
            stroke={C.g2g} strokeWidth={lit ? 3.5 : 2} opacity={lit ? 1 : 0.6}
            markerEnd="url(#ah-g2g)" filter={lit ? "url(#glow-g2g)" : undefined}
          />;
        })
      )}

      {Object.entries(s.rdg).map(([cid, ancestors]) =>
        ancestors.map(aid => {
          const ch = gMap[Number(cid)], an = gMap[aid];
          if (!ch || !an) return null;
          const lit = hlRdg.has(Number(cid));
          const dx = 15;
          return <line key={`r${cid}-${aid}`}
            x1={ch.x + dx} y1={ch.y - 8} x2={an.x + dx} y2={an.y + 24}
            stroke={C.rdg} strokeWidth={lit ? 3.5 : 2} strokeDasharray={lit ? "none" : "8 4"}
            opacity={lit ? 1 : 0.45} markerEnd="url(#ah-rdg)"
            filter={lit ? "url(#glow-rdg)" : undefined}
          />;
        })
      )}

      {users.map(u => {
        const pos = uPositions[u];
        if (!pos) return null;
        const lit = hlM2g.has(u);
        return s.m2g[u]?.map(gid => {
          const g = gMap[gid];
          if (!g) return null;
          return <line key={`m-${u}-${gid}`}
            x1={pos.x - 4} y1={pos.y + 6}
            x2={g.x + 60} y2={g.y + 8}
            stroke={lit ? C.m2g : (uColors[u] || C.muted)}
            strokeWidth={lit ? 2 : 0.8}
            opacity={lit ? 0.9 : 0.2}
            markerEnd="url(#ah-m2g)"
            filter={lit ? "url(#glow-m2g)" : undefined}
          />;
        });
      })}

      {groups.map(g => {
        const lit = hlNodes.has(g.k);
        return <g key={g.id}>
          <rect x={g.x - 62} y={g.y - 12} width={124} height={32} rx={10}
            fill={lit ? `${g.c}30` : `${g.c}12`}
            stroke={lit ? g.c : `${g.c}60`}
            strokeWidth={lit ? 2.5 : 1}
          />
          <text x={g.x} y={g.y + 7} textAnchor="middle" fontSize={12} fontFamily={F} fontWeight={700} fill={g.c}>{g.l}</text>
        </g>;
      })}

      {users.map(u => {
        const pos = uPositions[u];
        if (!pos) return null;
        const uc = uColors[u] || C.muted;
        const lit = hlM2g.has(u) || hlNodes.has(u);
        return <g key={u}>
          <rect x={pos.x - 30} y={pos.y - 10} width={60} height={22} rx={11}
            fill={lit ? `${uc}35` : `${uc}15`}
            stroke={lit ? C.white : uc} strokeWidth={lit ? 2 : 0.7}
          />
          <text x={pos.x} y={pos.y + 5} textAnchor="middle" fontSize={10} fontFamily={F} fontWeight={700} fill={uc}>{u}</text>
        </g>;
      })}

      <g transform="translate(10, 310)">
        <line x1={0} y1={0} x2={18} y2={0} stroke={C.m2g} strokeWidth={2}/>
        <text x={22} y={4} fontSize={9} fontFamily={F} fill={C.muted}>M2G</text>
        <line x1={60} y1={0} x2={78} y2={0} stroke={C.g2g} strokeWidth={2}/>
        <text x={82} y={4} fontSize={9} fontFamily={F} fill={C.muted}>G2G</text>
        <line x1={120} y1={0} x2={138} y2={0} stroke={C.rdg} strokeWidth={2} strokeDasharray="6 3"/>
        <text x={142} y={4} fontSize={9} fontFamily={F} fill={C.muted}>RDG</text>
      </g>
    </svg>
  );
}

function MiniIndex({ title, color, data, type, hl }) {
  const entries = Object.entries(data);
  const hlSet = new Set(hl || []);
  return (
    <div style={{
      background: `${color}08`, border: `1px solid ${color}30`, borderRadius: 12, padding: "10px 14px",
      flex: 1, minWidth: 0,
    }}>
      <div style={{ fontSize: 10, fontWeight: 800, letterSpacing: 2, color, fontFamily: F, marginBottom: 6, textTransform: "uppercase" }}>{title}</div>
      {entries.length === 0 ? (
        <div style={{ color: C.dim, fontSize: 11, fontFamily: F, fontStyle: "italic" }}>—</div>
      ) : entries.map(([k, v]) => {
        const lit = type === "m2g" ? hlSet.has(k) : type === "rdg" ? hlSet.has(Number(k)) : type === "g2g" ? hlSet.has(Number(k)) : hlSet.has(k);
        return (
          <div key={k} style={{
            display: "flex", gap: 6, fontFamily: F, fontSize: 11, padding: "2px 6px", borderRadius: 6,
            background: lit ? `${color}22` : "transparent",
            border: lit ? `1px solid ${color}55` : "1px solid transparent",
            marginBottom: 2,
          }}>
            <span style={{ color, fontWeight: 700, minWidth: 50 }}>
              {(type === "g2g" || type === "rdg") ? GS[Number(k)] || k : k}
            </span>
            <span style={{ color: C.muted }}>
              {type === "cav" ? String(v) : `{${(Array.isArray(v) ? v : []).map(id => GS[id] || id).join(", ")}}`}
            </span>
          </div>
        );
      })}
    </div>
  );
}

function OpLog({ ch }) {
  if (!ch || ch.length === 0) return <div style={{ color: C.dim, fontSize: 11, fontFamily: F, fontStyle: "italic" }}>No operations</div>;
  const opC = { SET: C.add, DEL: C.del, GET: C.get, HIT: C.cav, NOP: C.dim, SWAP: "#E040FB" };
  const idxC = { M2G: C.m2g, G2G: C.g2g, RDG: C.rdg, CAV: C.cav, QUERY: C.rdg, RESULT: C.cav, REDIS: "#E040FB" };
  return (
    <div style={{ display: "flex", flexDirection: "column", gap: 4 }}>
      {ch.map((c, i) => (
        <div key={i} style={{
          display: "flex", alignItems: "center", gap: 8, fontFamily: F, fontSize: 11,
          padding: "5px 10px", borderRadius: 8,
          background: `${opC[c.op] || C.dim}10`, border: `1px solid ${opC[c.op] || C.dim}25`,
        }}>
          <span style={{
            fontSize: 9, fontWeight: 900, letterSpacing: 1, padding: "2px 8px", borderRadius: 5,
            color: "#000", background: opC[c.op] || C.dim,
          }}>{c.op}</span>
          <span style={{ color: idxC[c.idx] || C.muted, fontWeight: 700 }}>{c.idx}</span>
          <span style={{ color: C.text }}>{c.k}</span>
        </div>
      ))}
    </div>
  );
}

export default function App() {
  const [tab, setTab] = useState(0);
  const [step, setStep] = useState(0);

  const wfs = [
    { l: "Offline pipeline", steps: offSteps, c: C.m2g, icon: "◆" },
    { l: "Live incremental", steps: liveSteps, c: C.g2g, icon: "⚡" },
    { l: "Permission check", steps: checkSteps, c: C.rdg, icon: "?" },
  ];

  const wf = wfs[tab];
  const cur = wf.steps[step];
  const total = wf.steps.length;

  useEffect(() => setStep(0), [tab]);

  const prev = useCallback(() => setStep(s => Math.max(0, s - 1)), []);
  const next = useCallback(() => setStep(s => Math.min(total - 1, s + 1)), [total]);

  useEffect(() => {
    const h = e => { if (e.key === "ArrowLeft") prev(); if (e.key === "ArrowRight") next(); };
    window.addEventListener("keydown", h);
    return () => window.removeEventListener("keydown", h);
  }, [prev, next]);

  return (
    <div style={{ background: C.bg, minHeight: "100vh", color: C.text, fontFamily: FD, padding: "20px 16px" }}>
      <link href="https://fonts.googleapis.com/css2?family=JetBrains+Mono:wght@400;600;700;800;900&family=Outfit:wght@400;600;700;800;900&family=Poppins:wght@400;600;700;800;900&display=swap" rel="stylesheet"/>

      <div style={{ maxWidth: 780, margin: "0 auto" }}>
        <div style={{ textAlign: "center", marginBottom: 20 }}>
          <h1 style={{
            fontSize: 32, fontWeight: 900, margin: 0, letterSpacing: -1,
            background: `linear-gradient(90deg, ${C.m2g}, ${C.rdg}, ${C.g2g}, ${C.cav})`,
            WebkitBackgroundClip: "text", WebkitTextFillColor: "transparent",
          }}>Leopard indexing</h1>
          <p style={{ color: C.muted, fontSize: 12, margin: "4px 0 0", fontFamily: F }}>
            Roaring bitmaps on SpiceDB · M2G · G2G · RDG · CAVEAT_PARAM
          </p>
        </div>

        <div style={{ display: "flex", gap: 6, marginBottom: 16 }}>
          {wfs.map((w, i) => (
            <button key={i} onClick={() => setTab(i)} style={{
              flex: 1, padding: "12px 0", borderRadius: 12, cursor: "pointer", border: "none",
              background: tab === i ? `${w.c}20` : C.surface,
              boxShadow: tab === i ? `0 0 20px ${w.c}30, inset 0 0 20px ${w.c}08` : "none",
              color: tab === i ? w.c : C.dim,
              fontFamily: FD, fontSize: 13, fontWeight: 800,
              transition: "all 0.25s",
              outline: tab === i ? `2px solid ${w.c}60` : `1px solid ${C.border}`,
            }}>
              <span style={{ fontSize: 16, marginRight: 6 }}>{w.icon}</span>{w.l}
            </button>
          ))}
        </div>

        <div style={{
          background: C.surface, borderRadius: 16, padding: "16px 20px",
          border: `1px solid ${C.border}`, marginBottom: 12,
          boxShadow: `0 0 40px ${wf.c}08`,
        }}>
          <div style={{ display: "flex", justifyContent: "space-between", alignItems: "center", marginBottom: 10 }}>
            <span style={{ fontSize: 10, fontWeight: 900, letterSpacing: 3, color: wf.c, fontFamily: F, textTransform: "uppercase" }}>
              Step {step + 1}/{total}
            </span>
            <div style={{ display: "flex", gap: 4 }}>
              {wf.steps.map((_, i) => (
                <div key={i} onClick={() => setStep(i)} style={{
                  width: i === step ? 28 : 10, height: 10, borderRadius: 5, cursor: "pointer",
                  background: i === step ? wf.c : i < step ? `${wf.c}50` : C.dim,
                  boxShadow: i === step ? `0 0 8px ${wf.c}80` : "none",
                  transition: "all 0.3s",
                }}/>
              ))}
            </div>
          </div>

          <h2 style={{ fontSize: 20, fontWeight: 900, margin: "0 0 4px", color: C.white }}>{cur.t}</h2>
          <p style={{ fontSize: 12, color: C.muted, margin: "0 0 14px", lineHeight: 1.7, fontFamily: F }}>{cur.d}</p>

          <OpLog ch={cur.ch} />

          <div style={{ display: "flex", gap: 8, marginTop: 14 }}>
            <button onClick={prev} disabled={step === 0} style={{
              padding: "8px 22px", borderRadius: 8, cursor: step === 0 ? "default" : "pointer",
              background: step === 0 ? C.card : `${wf.c}15`, border: `1px solid ${step === 0 ? C.dim : wf.c}40`,
              color: step === 0 ? C.dim : wf.c, fontFamily: F, fontSize: 12, fontWeight: 800,
            }}>← Back</button>
            <button onClick={next} disabled={step === total - 1} style={{
              padding: "8px 22px", borderRadius: 8, cursor: step === total - 1 ? "default" : "pointer",
              background: step === total - 1 ? C.card : wf.c, border: `1px solid ${step === total - 1 ? C.dim : wf.c}`,
              color: step === total - 1 ? C.dim : "#000", fontFamily: F, fontSize: 12, fontWeight: 900,
              boxShadow: step === total - 1 ? "none" : `0 0 16px ${wf.c}40`,
            }}>Next →</button>
            <span style={{ flex: 1 }}/>
            <span style={{ fontSize: 10, color: C.dim, fontFamily: F, alignSelf: "center" }}>← → arrow keys</span>
          </div>
        </div>

        <div style={{
          background: C.surface, borderRadius: 16, padding: "14px 16px 10px",
          border: `1px solid ${C.border}`, marginBottom: 12,
        }}>
          <div style={{ fontSize: 10, fontWeight: 800, letterSpacing: 3, color: C.dim, fontFamily: F, textTransform: "uppercase", marginBottom: 4 }}>
            Live graph
          </div>
          <MainGraph s={cur.s} hl={cur.hl} step={step} />
        </div>

        <div style={{ display: "grid", gridTemplateColumns: "1fr 1fr", gap: 8 }}>
          <MiniIndex title="M2G (direct)" color={C.m2g} data={cur.s.m2g} type="m2g" hl={cur.hl?.m2g}/>
          <MiniIndex title="G2G (contains)" color={C.g2g} data={cur.s.g2g} type="g2g" hl={cur.hl?.g2g}/>
          <MiniIndex title="RDG (ancestors)" color={C.rdg} data={cur.s.rdg} type="rdg" hl={cur.hl?.rdg}/>
          <MiniIndex title="CAVEAT_PARAM" color={C.cav} data={cur.s.cav} type="cav" hl={cur.hl?.cav}/>
        </div>
      </div>
    </div>
  );
}
