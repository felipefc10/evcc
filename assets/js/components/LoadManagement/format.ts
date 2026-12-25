import { dateParts, plainDateOf, timeZone, DAY_MS } from "@/utils/time";

// "Mon 28 Sep" in every language: the day before the month, never the US "Mon, Sep 28"
export function fmtDayShort(d: Date, locale?: string): string {
  const weekday = d.toLocaleDateString(locale, { weekday: "short", timeZone: timeZone() });
  const month = d.toLocaleDateString(locale, { month: "short", timeZone: timeZone() });
  return `${weekday} ${dateParts(d).day} ${month}`;
}

// calendar days from `now` to `d`: 0 today, 1 tomorrow
export function dayOffset(d: Date, now: Date): number {
  return (plainDateOf(d).ts - plainDateOf(now).ts) / DAY_MS;
}

// "today", "tomorrow", then "Mon 28 Sep"; `lower` for the middle of a sentence
export function fmtDay(d: Date, now: Date, t: (key: string) => string, locale: string, lower = false): string {
  const days = dayOffset(d, now);
  if (days === 0) return t(`loadManagement.supercharge.${lower ? "todayLower" : "today"}`);
  if (days === 1) return t(`loadManagement.supercharge.${lower ? "tomorrowLower" : "tomorrow"}`);
  return fmtDayShort(d, locale);
}
