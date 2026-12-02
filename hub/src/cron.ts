// Cron schedules: "minute hour day-of-month month day-of-week", in a time
// zone. Each field is *, a number, a range (1-5), a step (*/15, 9-17/2) or a
// list of those (1,15). Day of week is 0-6 from Sunday (7 is Sunday too). As
// in cron, if both day fields are restricted, a day matching either runs.

export interface Cron {
  minutes: number[];
  hours: number[];
  days: Set<number>;
  months: Set<number>;
  weekdays: Set<number>;
  anyDay: boolean; // day of month is *
  anyWeekday: boolean; // day of week is *
}

function field(text: string, lo: number, hi: number, name: string): number[] {
  const out = new Set<number>();
  for (const part of text.split(",")) {
    const m = /^(\*|(\d+)(?:-(\d+))?)(?:\/(\d+))?$/.exec(part.trim());
    if (!m) throw new Error(`bad ${name}: ${part}`);
    let a = lo;
    let b = hi;
    if (m[2] !== undefined) {
      a = Number(m[2]);
      b = m[3] !== undefined ? Number(m[3]) : m[4] !== undefined ? hi : a;
    }
    const step = m[4] !== undefined ? Number(m[4]) : 1;
    if (a < lo || b > hi || a > b || step < 1) throw new Error(`${name} out of range: ${part}`);
    for (let v = a; v <= b; v += step) out.add(v);
  }
  return [...out].sort((x, y) => x - y);
}

export function parseCron(text: string): Cron {
  const f = text.trim().split(/\s+/);
  if (f.length !== 5) throw new Error("a schedule has five fields: minute hour day-of-month month day-of-week");
  const weekdays = new Set(field(f[4], 0, 7, "day of week").map((d) => d % 7));
  return {
    minutes: field(f[0], 0, 59, "minute"),
    hours: field(f[1], 0, 23, "hour"),
    days: new Set(field(f[2], 1, 31, "day of month")),
    months: new Set(field(f[3], 1, 12, "month")),
    weekdays,
    anyDay: f[2].trim() === "*",
    anyWeekday: f[4].trim() === "*",
  };
}

// The wall-clock time in zone at instant t.
function localParts(t: number, zone: string) {
  const parts = new Intl.DateTimeFormat("en-US", {
    timeZone: zone,
    hourCycle: "h23",
    year: "numeric",
    month: "numeric",
    day: "numeric",
    hour: "numeric",
    minute: "numeric",
    second: "numeric",
  }).formatToParts(new Date(t));
  const get = (type: string) => Number(parts.find((p) => p.type === type)?.value);
  return { year: get("year"), month: get("month"), day: get("day"), hour: get("hour"), minute: get("minute"), second: get("second") };
}

// zone's offset from UTC at instant t, in ms.
function offset(t: number, zone: string): number {
  const p = localParts(t, zone);
  return Date.UTC(p.year, p.month - 1, p.day, p.hour, p.minute, p.second) - Math.floor(t / 1000) * 1000;
}

// The instant at which zone's clocks read the given time. When clocks fall
// back and read it twice, the first; when they spring forward past it, the
// instant just after the skip.
function zonedTime(year: number, month: number, day: number, hour: number, minute: number, zone: string): number {
  const asUtc = Date.UTC(year, month - 1, day, hour, minute);
  const before = offset(asUtc - 12 * 3600_000, zone);
  const after = offset(asUtc + 12 * 3600_000, zone);
  const reads = (t: number) => {
    const p = localParts(t, zone);
    return p.hour === hour && p.minute === minute && p.day === day;
  };
  const fits = [asUtc - before, asUtc - after].filter(reads).sort((a, b) => a - b);
  return fits.length ? fits[0] : asUtc - before;
}

export function validZone(zone: string): boolean {
  try {
    new Intl.DateTimeFormat("en-US", { timeZone: zone });
    return true;
  } catch {
    return false;
  }
}

// nextRun is the first instant after `after` (ms) at which the schedule runs,
// or null if there's none within two years.
export function nextRun(c: Cron, zone: string, after: number): number | null {
  const start = localParts(after, zone);
  let date = Date.UTC(start.year, start.month - 1, start.day);
  for (let i = 0; i < 732; i++, date += 86400_000) {
    const d = new Date(date);
    const year = d.getUTCFullYear();
    const month = d.getUTCMonth() + 1;
    const day = d.getUTCDate();
    if (!c.months.has(month)) continue;
    const domOk = c.days.has(day);
    const dowOk = c.weekdays.has(d.getUTCDay());
    const dayOk = c.anyDay && c.anyWeekday ? true : c.anyDay ? dowOk : c.anyWeekday ? domOk : domOk || dowOk;
    if (!dayOk) continue;
    for (const h of c.hours) {
      for (const mi of c.minutes) {
        const t = zonedTime(year, month, day, h, mi, zone);
        if (t > after) return t;
      }
    }
  }
  return null;
}
