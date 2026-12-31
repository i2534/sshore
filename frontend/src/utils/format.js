const SIZE_UNITS = ['B', 'KB', 'MB', 'GB', 'TB']

/**
 * Format a byte count for display (e.g. "512 B", "1.5 MB").
 * Returns emptyLabel when bytes is null, undefined, empty string, or 0.
 */
export function fmtSize(bytes, emptyLabel = '--') {
  if (bytes == null || bytes === 0 || bytes === '') return emptyLabel
  let i = 0
  let v = Number(bytes)
  while (v >= 1024 && i < SIZE_UNITS.length - 1) {
    v /= 1024
    i++
  }
  return v.toFixed(v >= 100 || i === 0 ? 0 : 1) + ' ' + SIZE_UNITS[i]
}
