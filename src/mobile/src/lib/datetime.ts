/** Date and time as shown across the app, e.g. "06/12/2026, 14:30:00" (en-GB, device time zone). */
export function formatDateTime(value: string | number | Date): string {
  return new Date(value).toLocaleString('en-GB');
}
