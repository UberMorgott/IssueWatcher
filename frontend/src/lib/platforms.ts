import type { Capabilities, ItemKind } from '../api/types'

/** Platforms in display order (GitHub first). */
export const PLATFORMS = ['github', 'nexus', 'curseforge', 'factorio', 'steam'] as const
export type PlatformId = (typeof PLATFORMS)[number]

export const PLATFORM_NAMES: Record<string, string> = {
  github: 'GitHub',
  nexus: 'Nexus Mods',
  curseforge: 'CurseForge',
  factorio: 'Factorio Mod Portal',
  steam: 'Steam Workshop',
}

export const platformName = (id: string) => PLATFORM_NAMES[id] ?? id

/** Mod platforms: their projects are mod pages, linked to a GitHub code project. */
export const isModPlatform = (id: string) => !!id && id !== 'github'

/** Items that support the local «Решено» flag (comment threads not closed on the portal, plus Factorio bugs). */
export const canLocalResolve = (it: { kind: string; platform?: string; state?: string; resolved?: boolean; closedAt?: string }) =>
  (it.kind === 'comment' && !it.closedAt) || (it.kind === 'bug' && it.platform === 'factorio' && (it.state === 'open' || !!it.resolved))

export const ITEM_KINDS: ItemKind[] = ['issue', 'comment', 'bug']

/** What a platform's items allow when its capabilities are not loaded yet. */
export function fallbackCaps(platform: string): Capabilities {
  const gh = platform === 'github' || !platform
  return {
    listProjects: true,
    syncItems: true,
    listComments: true,
    reply: platform !== 'steam' && platform !== 'factorio',
    setLabels: gh,
    setStatus: false,
    createPR: gh,
    auth: '',
    kinds: gh ? ['issue'] : platform === 'nexus' || platform === 'factorio' ? ['comment', 'bug'] : ['comment'],
    replyThreaded: platform !== 'steam',
    ...(platform === 'steam' ? { maxReply: STEAM_MAX_REPLY } : {}),
  }
}

/** Reply limit of a platform without its own (GitHub: 65536 characters; internal/provider DefaultMaxReply). */
export const DEFAULT_MAX_REPLY = 65536
/** Steam refuses a comment of 1000 characters or more (internal/provider/steam MaxReply). */
export const STEAM_MAX_REPLY = 999

/** The longest reply a platform accepts, in characters. */
export const replyLimit = (caps: Pick<Capabilities, 'maxReply'>) => (caps.maxReply && caps.maxReply > 0 ? caps.maxReply : DEFAULT_MAX_REPLY)

/** A reply's length as platforms count it: characters (code points), not UTF-16 units. */
export const replyLength = (body: string) => [...body].length

/** The reply (as sent: trimmed) is longer than limit. */
export const replyTooLong = (body: string, limit: number) => replyLength(body.trim()) > limit

/** Item reference for crumbs and toasts: owner/repo#12 on GitHub, the mod page name elsewhere. */
export const itemRef = (it: { repo: string; number: number; platform?: string }) =>
  isModPlatform(it.platform ?? '') ? it.repo : `${it.repo}#${it.number}`

/** A job's platform: its project key's prefix (platform:external_id), else its project's; GitHub when unknown. */
export function jobPlatform(j: { projectKey?: string; projectId: number }, repos: readonly { id: number; platform: string }[]): string {
  const k = j.projectKey ?? ''
  const i = k.indexOf(':')
  return i > 0 ? k.slice(0, i) : (repos.find((r) => r.id === j.projectId)?.platform || 'github')
}

/** A live event's platform, found by its project name ('' when no synced project has that name). */
export const repoPlatform = (repo: string, repos: readonly { name: string; platform: string }[]) => repos.find((r) => r.name === repo)?.platform ?? ''
