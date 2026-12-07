import type { KeyboardEvent } from "react";
import type { DispatchCall } from "../../services/dispatch";
import { MAP_HEIGHT, MAP_WIDTH, hasPosition, label, place, toMap } from "./dispatchLogic";

// A mock map of the city: original, hand-drawn geometry (no map tiles, no
// game art), in game coordinates so calls land where the game says they
// are. The districts and roads are named after the places the simulator
// uses. For a real server, swap this drawing and MAP_BOUNDS for your map.

type P = [number, number]; // game x (east), y (north)

const pts = (list: P[]) =>
  list
    .map(([x, y]) => {
      const { mx, my } = toMap(x, y);
      return `${mx},${my}`;
    })
    .join(" ");

const WATER: P[][] = [
  // the bay to the west, with the far shore beyond it
  [[-1720, -1800], [-1640, -700], [-1760, 300], [-1580, 760], [-1300, 640], [-1060, 330], [-985, -100], [-1000, -600],
    [-720, -1000], [-450, -1300], [-300, -1800]],
  // the bay to the south-east
  [[-150, -1800], [100, -1250], [450, -1150], [650, -1050], [1000, -1100], [1450, -980], [2000, -1060], [2000, -1800]],
];

// The river, winding north to south into the bay.
const RIVER: P[] = [[600, 1900], [540, 1450], [610, 950], [520, 520], [470, 80], [560, -380], [500, -800], [470, -1170]];

// Major roads, with the label drawn at `at`.
const ROADS: { name: string; path: P[]; at: P; vertical?: boolean }[] = [
  { name: "Dale Mabry Hwy", path: [[215, -1700], [215, 1850]], at: [215, 1000], vertical: true },
  { name: "Kennedy Blvd", path: [[-990, -640], [1950, -640]], at: [-560, -640] },
  { name: "Hillsborough Ave", path: [[-1250, 380], [1950, 380]], at: [-640, 380] },
  { name: "Busch Blvd", path: [[-600, 1210], [1950, 1210]], at: [1350, 1210] },
  { name: "Fowler Ave", path: [[-600, 1630], [1950, 1630]], at: [1350, 1630] },
  { name: "7th Ave", path: [[700, -455], [1950, -455]], at: [1350, -455] },
  { name: "Gandy Blvd", path: [[-1720, -1490], [40, -1490]], at: [-1100, -1490] },
  { name: "Bayshore Blvd", path: [[110, -1230], [450, -1120], [650, -1010], [820, -1000]], at: [700, -1150] },
  { name: "Courtney Campbell Cswy", path: [[-1680, -110], [-910, -210]], at: [-1300, -90] },
];

// The freeways: drawn heavier, no label.
const FREEWAYS: P[][] = [
  [[-1700, -60], [-985, -150], [-200, -520], [400, -680], [720, -520], [820, 0], [720, 900], [660, 1900]],
  [[720, -520], [1300, -380], [1950, -300]],
];

const DISTRICTS: { name: string; at: P; water?: boolean }[] = [
  { name: "Rocky Point", at: [-780, -10] },
  { name: "Westshore", at: [-260, -470] },
  { name: "South Tampa", at: [-20, -1080] },
  { name: "Hyde Park", at: [470, -880] },
  { name: "Channel District", at: [1100, -810] },
  { name: "Ybor City", at: [1100, -300] },
  { name: "Seminole Heights", at: [900, 520] },
  { name: "North Tampa", at: [1000, 1330] },
  { name: "University", at: [1000, 1760] },
  { name: "Gandy", at: [-300, -1350] },
  { name: "Pinellas", at: [-1780, 1250] },
  { name: "Old Tampa Bay", at: [-1330, -820], water: true },
  { name: "Hillsborough Bay", at: [1100, -1450], water: true },
];

const PRIORITY_FILL: Record<number, string> = { 1: "var(--accent)", 2: "#f59e0b", 3: "#9ca3af" };

/**
 * The live map: one marker per call that has coordinates, colored by
 * priority. Urgent backup rings; new P1s pulse. Click (or Enter) opens the
 * call. It re-renders whenever the board's calls change, which the live
 * stream drives, so markers appear, move and leave in real time.
 */
export default function CityMap({
  calls,
  highlight,
  onOpen,
}: {
  calls: DispatchCall[];
  highlight: Set<number>;
  onOpen: (id: number) => void;
}) {
  const placed = calls.filter(hasPosition);
  // Most urgent drawn last, so it sits on top where markers overlap.
  placed.sort((a, b) => b.priority - a.priority || a.id - b.id);

  const key = (id: number) => (e: KeyboardEvent) => {
    if (e.key === "Enter" || e.key === " ") {
      e.preventDefault();
      onOpen(id);
    }
  };

  return (
    <figure className="rounded-lg border border-[var(--border-color)] bg-[var(--bg-surface)] overflow-hidden">
      <svg
        viewBox={`0 0 ${MAP_WIDTH} ${MAP_HEIGHT}`}
        preserveAspectRatio="xMidYMid meet"
        className="block w-full h-auto max-h-[78vh]"
        role="img"
        aria-label={`City map with ${placed.length} call${placed.length === 1 ? "" : "s"}`}
      >
        <defs>
          <pattern id="blocks" width="120" height="120" patternUnits="userSpaceOnUse">
            <path d="M120 0H0V120" fill="none" stroke="var(--border-color)" strokeWidth="3" />
          </pattern>
        </defs>

        {/* land with a street grid, then water over it */}
        <rect width={MAP_WIDTH} height={MAP_HEIGHT} fill="var(--bg-surface)" />
        <rect width={MAP_WIDTH} height={MAP_HEIGHT} fill="url(#blocks)" opacity="0.6" />
        {WATER.map((w, i) => (
          <polygon key={i} points={pts(w)} fill="rgb(56 189 248 / 0.12)" stroke="rgb(56 189 248 / 0.35)" strokeWidth="6" />
        ))}
        <polyline points={pts(RIVER)} fill="none" stroke="rgb(56 189 248 / 0.3)" strokeWidth="34" strokeLinecap="round" strokeLinejoin="round" />

        {/* roads */}
        {FREEWAYS.map((f, i) => (
          <polyline key={i} points={pts(f)} fill="none" stroke="var(--text-muted)" strokeOpacity="0.45" strokeWidth="26" strokeLinejoin="round" />
        ))}
        {ROADS.map((r) => (
          <polyline key={r.name} points={pts(r.path)} fill="none" stroke="var(--text-muted)" strokeOpacity="0.35" strokeWidth="12" strokeLinejoin="round" />
        ))}
        {ROADS.map((r) => {
          const { mx, my } = toMap(...r.at);
          return (
            <text
              key={r.name}
              x={mx}
              y={my - 18}
              transform={r.vertical ? `rotate(-90 ${mx} ${my})` : undefined}
              textAnchor="middle"
              fontSize="44"
              fill="var(--text-muted)"
              opacity="0.9"
            >
              {r.name}
            </text>
          );
        })}
        {DISTRICTS.map((d) => {
          const { mx, my } = toMap(...d.at);
          return (
            <text
              key={d.name}
              x={mx}
              y={my}
              textAnchor="middle"
              fontSize={d.water ? 54 : 58}
              fontWeight={d.water ? 500 : 700}
              fontStyle={d.water ? "italic" : undefined}
              letterSpacing={d.water ? 2 : 4}
              fill={d.water ? "rgb(56 189 248)" : "var(--text-secondary)"}
              opacity={d.water ? 0.6 : 0.55}
            >
              {d.water ? d.name : d.name.toUpperCase()}
            </text>
          );
        })}

        {/* calls */}
        {placed.map((c) => {
          const { mx, my, outside } = toMap(c.location.x!, c.location.y!);
          const fill = PRIORITY_FILL[c.priority] ?? PRIORITY_FILL[3];
          const urgent = c.backupRequest?.urgent === true;
          const fresh = highlight.has(c.id);
          const name = `P${c.priority} ${label(c.nature)} #${c.id}, ${place(c.location)}${urgent ? ", officer needs assistance" : ""}`;
          return (
            <g
              key={c.id}
              role="button"
              tabIndex={0}
              aria-label={name}
              onClick={() => onOpen(c.id)}
              onKeyDown={key(c.id)}
              className="cursor-pointer outline-none [&:focus-visible>circle.ring]:stroke-[var(--text-primary)]"
            >
              <title>{`${name}\n${c.summary}${outside ? "\n(outside the map area)" : ""}`}</title>
              {(urgent || (fresh && c.priority === 1)) && (
                <circle
                  cx={mx}
                  cy={my}
                  r={urgent ? 120 : 90}
                  fill="none"
                  stroke={fill}
                  strokeWidth="10"
                  className="motion-safe:animate-ping"
                  style={{ transformBox: "fill-box", transformOrigin: "center" }}
                />
              )}
              <circle className="ring" cx={mx} cy={my} r="52" fill="var(--bg-page)" stroke={fill} strokeWidth="10" strokeDasharray={outside ? "18 12" : undefined} />
              <circle cx={mx} cy={my} r="30" fill={fill} />
              {c.units.length > 0 && (
                <text x={mx + 70} y={my + 16} fontSize="46" fontWeight="600" fill="var(--text-primary)">
                  {c.units.map((u) => u.callsign).join(" · ")}
                </text>
              )}
            </g>
          );
        })}
      </svg>

      <figcaption className="flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-[var(--text-secondary)] border-t border-[var(--border-color)] bg-[var(--bg-surface)] px-3 py-2">
        {[1, 2, 3].map((p) => (
          <span key={p} className="inline-flex items-center gap-1">
            <span className="w-2.5 h-2.5 rounded-full" style={{ background: PRIORITY_FILL[p] }} /> P{p}
          </span>
        ))}
        <span className="inline-flex items-center gap-1">
          <span className="w-3 h-3 rounded-full border-2 border-[var(--accent)]" /> Officer needs assistance
        </span>
        <span className="text-[var(--text-muted)]">Mock map · positions from the game</span>
      </figcaption>
    </figure>
  );
}
