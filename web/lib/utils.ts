import { clsx, type ClassValue } from 'clsx'
import { twMerge } from 'tailwind-merge'

export function cn(...inputs: ClassValue[]) {
  return twMerge(clsx(inputs))
}

// Building a formatter per call is what makes toLocaleTimeString slow; a board
// renders one timestamp per message, so share a single instance.
const clockFormat = new Intl.DateTimeFormat([], { hour: '2-digit', minute: '2-digit' })

export function formatClock(date: Date): string {
  return clockFormat.format(date)
}
