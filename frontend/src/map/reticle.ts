import type { Alert } from "@/api/types";

/**
 * A scope reticle framing each alert's zone, in map coordinates so it scales
 * with the zoom: four corner brackets on the zone, a crosshair through its
 * centre running past the frame, graduated near the centre, and a ring at the
 * centre (a point, drawn by a circle layer). The zone itself is a clear
 * polygon, for hover and click.
 */
export function reticleGeoJSON(
  alerts: Alert[],
  selected: string | null,
  hovered: string | null,
) {
  const features: unknown[] = [];
  const line = (coords: [number, number][], props: Record<string, unknown>) =>
    features.push({
      type: "Feature",
      properties: props,
      geometry: { type: "LineString", coordinates: coords },
    });
  for (const a of alerts) {
    const { minLat: s, maxLat: n, minLon: w, maxLon: e } = a.zone;
    const cx = (w + e) / 2;
    const cy = (s + n) / 2;
    const dx = e - w;
    const dy = n - s;
    const base = {
      id: a.id,
      severity: a.severity,
      on: a.id === selected || a.id === hovered,
    };
    features.push({
      type: "Feature",
      properties: { ...base, part: "area" },
      geometry: {
        type: "Polygon",
        coordinates: [
          [
            [w, s],
            [e, s],
            [e, n],
            [w, n],
            [w, s],
          ],
        ],
      },
    });
    // Corner brackets, a fifth of each side.
    const bx = dx * 0.2;
    const by = dy * 0.2;
    for (const [x, y, sx, sy] of [
      [w, n, 1, -1],
      [e, n, -1, -1],
      [e, s, -1, 1],
      [w, s, 1, 1],
    ] as const) {
      line(
        [
          [x + sx * bx, y],
          [x, y],
          [x, y + sy * by],
        ],
        { ...base, part: "bracket" },
      );
    }
    // Crosshair past the frame, broken around the ring.
    const ox = dx * 0.25;
    const oy = dy * 0.25;
    const gx = dx * 0.04;
    const gy = dy * 0.04;
    line(
      [
        [w - ox, cy],
        [cx - gx, cy],
      ],
      { ...base, part: "cross" },
    );
    line(
      [
        [cx + gx, cy],
        [e + ox, cy],
      ],
      { ...base, part: "cross" },
    );
    line(
      [
        [cx, n + oy],
        [cx, cy + gy],
      ],
      { ...base, part: "cross" },
    );
    line(
      [
        [cx, cy - gy],
        [cx, s - oy],
      ],
      { ...base, part: "cross" },
    );
    // Graduations: four each side of the centre.
    for (let i = 1; i <= 4; i++) {
      const tx = gx + dx * 0.05 * i;
      const ty = gy + dy * 0.05 * i;
      const lx = dy * 0.025;
      const ly = dx * 0.025;
      for (const sign of [-1, 1]) {
        line(
          [
            [cx + sign * tx, cy - lx],
            [cx + sign * tx, cy + lx],
          ],
          { ...base, part: "tick" },
        );
        line(
          [
            [cx - ly, cy + sign * ty],
            [cx + ly, cy + sign * ty],
          ],
          { ...base, part: "tick" },
        );
      }
    }
    features.push({
      type: "Feature",
      properties: { ...base, part: "ring" },
      geometry: { type: "Point", coordinates: [cx, cy] },
    });
  }
  return { type: "FeatureCollection" as const, features };
}

export const SEVERITY_LABEL: Record<number, string> = {
  1: "faible",
  2: "moyenne",
  3: "élevée",
};
