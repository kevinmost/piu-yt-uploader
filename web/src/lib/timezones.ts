export interface TimezoneOption {
  value: string;
  label: string;
  offsetMinutes: number;
}

const FALLBACK_TIMEZONES: string[] = [
  "Pacific/Honolulu",
  "America/Anchorage",
  "America/Los_Angeles",
  "America/Denver",
  "America/Phoenix",
  "America/Chicago",
  "America/New_York",
  "America/Toronto",
  "America/Sao_Paulo",
  "Atlantic/Azores",
  "UTC",
  "Europe/London",
  "Europe/Paris",
  "Europe/Berlin",
  "Europe/Athens",
  "Europe/Moscow",
  "Asia/Dubai",
  "Asia/Kolkata",
  "Asia/Bangkok",
  "Asia/Singapore",
  "Asia/Shanghai",
  "Asia/Taipei",
  "Asia/Seoul",
  "Asia/Tokyo",
  "Australia/Brisbane",
  "Australia/Sydney",
  "Pacific/Auckland",
];

function parseOffsetMinutes(offsetText: string): number {
  const normalized = offsetText.replace("GMT", "").replace("UTC", "").trim();
  if (!normalized) return 0;
  const match = normalized.match(/^([+-])(\d{1,2})(?::?(\d{2}))?$/);
  if (!match) return 0;
  const sign = match[1] === "-" ? -1 : 1;
  const hours = Number.parseInt(match[2], 10);
  const mins = match[3] ? Number.parseInt(match[3], 10) : 0;
  return sign * (hours * 60 + mins);
}

function formatOffsetLabel(offsetMinutes: number): string {
  if (offsetMinutes === 0) return "UTC+00:00";
  const sign = offsetMinutes < 0 ? "-" : "+";
  const abs = Math.abs(offsetMinutes);
  const hh = String(Math.floor(abs / 60)).padStart(2, "0");
  const mm = String(abs % 60).padStart(2, "0");
  return `UTC${sign}${hh}:${mm}`;
}

function getOffsetMinutesForZone(tz: string, refDate: Date): number {
  try {
    const parts = new Intl.DateTimeFormat("en-US", {
      timeZone: tz,
      timeZoneName: "shortOffset",
    }).formatToParts(refDate);
    const tzPart = parts.find((p) => p.type === "timeZoneName")?.value || "";
    return parseOffsetMinutes(tzPart);
  } catch {
    return 0;
  }
}

export function detectTimezone(): string {
  try {
    const detected = Intl.DateTimeFormat().resolvedOptions().timeZone;
    if (detected && typeof detected === "string") return detected;
  } catch {
    // Fall back to UTC below.
  }
  return "UTC";
}

let cachedOptions: TimezoneOption[] | null = null;

export function getSortedTimezones(): TimezoneOption[] {
  if (cachedOptions) return cachedOptions;

  let zones: string[];
  try {
    const intlAny = Intl as typeof Intl & {
      supportedValuesOf?: (key: string) => string[];
    };
    const supported = intlAny.supportedValuesOf?.("timeZone");
    zones = Array.isArray(supported) && supported.length > 0 ? supported.slice() : FALLBACK_TIMEZONES.slice();
  } catch {
    zones = FALLBACK_TIMEZONES.slice();
  }

  if (!zones.includes("UTC")) {
    zones.push("UTC");
  }

  const now = new Date();
  const options: TimezoneOption[] = zones.map((tz) => {
    const offsetMinutes = getOffsetMinutesForZone(tz, now);
    return {
      value: tz,
      label: `(${formatOffsetLabel(offsetMinutes)}) ${tz}`,
      offsetMinutes,
    };
  });

  options.sort((a, b) => {
    if (a.offsetMinutes !== b.offsetMinutes) return a.offsetMinutes - b.offsetMinutes;
    return a.value.localeCompare(b.value);
  });

  cachedOptions = options;
  return options;
}

export function ensureTimezoneOption(options: TimezoneOption[], current: string): TimezoneOption[] {
  const trimmed = current.trim();
  if (!trimmed || options.some((opt) => opt.value === trimmed)) {
    return options;
  }
  const offsetMinutes = getOffsetMinutesForZone(trimmed, new Date());
  const next = [
    ...options,
    {
      value: trimmed,
      label: `(${formatOffsetLabel(offsetMinutes)}) ${trimmed}`,
      offsetMinutes,
    },
  ];
  next.sort((a, b) => {
    if (a.offsetMinutes !== b.offsetMinutes) return a.offsetMinutes - b.offsetMinutes;
    return a.value.localeCompare(b.value);
  });
  return next;
}
