// Quick send (docs/orchestration.md, "Quick send"): a user message queued in
// a standing paddler's inbox from anywhere in the UI.
import type { FederationHost, PaddlerSettings, PaddlerView, QuickSendAttachment } from './wire';
import { LOCAL_HOST_ID, isLocalHost } from './store';
import type { HostPaddlers } from './store';
import { hostRefLabel, readableHosts } from './messaging';
import { fuzzyFilterFields } from './fuzzy';
import { storedToken } from './ws/client';

// Typed by hand, it names whichever session is focused when the message is sent.
export const CURRENT_SESSION_TOKEN = '@current-session';

export interface QuickSendTarget {
  // "<hostId>/<slug>", the daemon's preference key; hostId is LOCAL_HOST_ID here.
  key: string;
  hostId: string;
  hostLabel: string;
  slug: string;
  name: string;
  paused: boolean;
}

export interface QuickSendPrefs {
  default: string;
  // Target key → last use, ms since epoch.
  recent: Record<string, number>;
}

// waiting: kept until an invite is redeemed (listed as a held message, not as
// a recent send); queued: waiting in the inbox; pending: a session is handling it.
export type QuickSendStatus = 'waiting' | 'sending' | 'queued' | 'pending' | 'delivered' | 'failed' | 'removed';

export interface QuickSendRecord {
  id: string;
  key: string;
  name: string;
  hostLabel: string;
  preview: string;
  at: number;
  status: QuickSendStatus;
  error?: string;
}

export const QUICK_SEND_HISTORY = 20;

export function quickSendKey(hostId: string, slug: string): string {
  return `${isLocalHost(hostId) ? LOCAL_HOST_ID : hostId}/${slug}`;
}

// Every registered, valid, unarchived paddler on a host this Tandem can read.
export function quickSendTargets(hosts: FederationHost[], paddlersByHost: Record<string, HostPaddlers>): QuickSendTarget[] {
  return readableHosts(hosts).flatMap((host) => {
    const hostId = host.local || isLocalHost(host.id) ? LOCAL_HOST_ID : host.id;
    const hostLabel = hostRefLabel(hosts, host);
    return (paddlersByHost[hostId]?.paddlers ?? [])
      .filter((paddler: PaddlerView) => !paddler.error && paddler.status !== 'archived')
      .map((paddler) => ({ key: quickSendKey(hostId, paddler.slug), hostId, hostLabel, slug: paddler.slug, name: paddler.name || paddler.slug, paused: paddler.status === 'paused' }));
  });
}

// Most recently used first; break ties and order unused targets by display name.
export function orderQuickSendTargets(targets: QuickSendTarget[], recent?: QuickSendPrefs['recent']): QuickSendTarget[] {
  return [...targets].sort((a, b) => {
    const ra = recent?.[a.key] ?? -Infinity;
    const rb = recent?.[b.key] ?? -Infinity;
    if (ra !== rb) return rb > ra ? 1 : -1;
    return a.name.localeCompare(b.name) || a.key.localeCompare(b.key);
  });
}

// Fuzzy filter over display name, slug and host; an empty query keeps the order.
export function filterQuickSendTargets(query: string, ordered: QuickSendTarget[]): QuickSendTarget[] {
  return fuzzyFilterFields(query.trim(), ordered, (target) => [
    [target.name, 3],
    [target.slug, 3],
    [`${target.hostLabel}/${target.slug}`, 2],
    [target.hostLabel, 1],
  ]);
}

const CURRENT_SESSION_PATTERN = /(^|\s)@current-session(?=$|[\s.,;:!?)\]])/g;

// Replaces each `@current-session` with the focused session's mention. Throws
// when the text uses it and no session is focused.
export function expandCurrentSession(text: string, ref: string | null): string {
  return text.replace(CURRENT_SESSION_PATTERN, (_match, lead: string) => {
    if (!ref) throw new Error(`${CURRENT_SESSION_TOKEN} needs a focused session`);
    return `${lead}${ref}`;
  });
}

// What a daemon inbox state or settle outcome means for a sent message.
export function quickSendStatus(state: string | undefined): QuickSendStatus {
  switch (state) {
    case 'claimed':
      return 'pending';
    case 'done':
      return 'delivered';
    case 'failed':
      return 'failed';
    case 'discarded':
      return 'removed';
    default:
      return 'queued';
  }
}

// Attached files are uploaded before the quick_send that names them; the
// daemon enforces the same limits (internal/wsserver/quick_send.go,
// internal/orchestration/quick_send_files.go).
export const QUICK_SEND_MAX_FILES = 10;
export const QUICK_SEND_MAX_FILE_BYTES = 1000 * 1024 * 1024;
export const QUICK_SEND_MAX_IMAGES = 4;
export const QUICK_SEND_MAX_IMAGE_BYTES = 10 * 1024 * 1024;
const PROMPT_IMAGE_TYPES = new Set(['image/png', 'image/jpeg', 'image/gif', 'image/webp']);

export const isPromptImage = (file: File) => PROMPT_IMAGE_TYPES.has(file.type);

// Why files cannot be attached, or null when they all fit.
export function quickSendFilesError(files: File[]): string | null {
  if (files.length > QUICK_SEND_MAX_FILES) return `Quick send takes at most ${QUICK_SEND_MAX_FILES} attachments.`;
  const huge = files.find((file) => file.size > QUICK_SEND_MAX_FILE_BYTES);
  if (huge) return `${huge.name} is larger than 1000 MB.`;
  const images = files.filter(isPromptImage);
  if (images.length > QUICK_SEND_MAX_IMAGES) return `Quick send takes at most ${QUICK_SEND_MAX_IMAGES} images.`;
  const large = images.find((file) => file.size > QUICK_SEND_MAX_IMAGE_BYTES);
  return large ? `${large.name} is larger than 10 MB.` : null;
}

// Uploads one attachment for a quick send to a paddler on hostId (undefined:
// the browsed daemon), which relays it there, and resolves its upload id.
export function uploadQuickSendFile(file: File, hostId: string | undefined, onProgress: (loaded: number) => void): Promise<QuickSendAttachment> {
  return new Promise((resolve, reject) => {
    const request = new XMLHttpRequest();
    request.open('POST', `/api/quick-send/uploads${hostId ? `?hostId=${encodeURIComponent(hostId)}` : ''}`);
    const token = storedToken();
    if (token) request.setRequestHeader('Authorization', `Bearer ${token}`);
    request.upload.onprogress = (event) => onProgress(event.loaded);
    request.onload = () => {
      let body: { uploadId?: string; error?: string } | null = null;
      try { body = JSON.parse(request.responseText); } catch { /* reported below */ }
      if (request.status >= 200 && request.status < 300 && body?.uploadId) {
        resolve({ name: file.name, mimeType: file.type, uploadId: body.uploadId });
      } else {
        reject(new Error(`${file.name}: ${body?.error ?? `upload failed (${request.status})`}`));
      }
    };
    request.onerror = () => reject(new Error(`${file.name}: upload failed (network error)`));
    request.send(file);
  });
}

// The unsent draft survives a reload: the text and chosen paddler under one
// key, rewritten as the user types, and the attachments under another,
// rewritten only when they change. Attachments are base64 and can outgrow the
// storage quota; then only the text and paddler are kept. Files past
// DRAFT_FILES_MAX_BYTES are not even read, since they cannot fit.
const DRAFT_KEY = 'tandem.quickSendDraft';
const DRAFT_FILES_KEY = 'tandem.quickSendDraftFiles';
const DRAFT_FILES_MAX_BYTES = 4 * 1024 * 1024;

export interface QuickSendDraft {
  text: string;
  // Target key chosen in the picker; null follows the default.
  target: string | null;
  // Settings chosen for the session this message starts, for one target only.
  launch: QuickSendLaunch | null;
  files: File[];
}

export interface QuickSendLaunch {
  key: string;
  settings: PaddlerSettings;
}

// What a launch differs in, short enough for the composer's header.
export function launchSummary({ launch }: PaddlerSettings): string {
  if (!launch) return 'browser';
  const { model, effort } = launch.profile;
  return [model?.split('/').pop() || launch.harness || launch.agent || 'automatic', effort].filter(Boolean).join(' · ');
}

interface EncodedFile {
  name: string;
  mimeType: string;
  dataB64: string;
}

interface StoredFile extends EncodedFile {
  lastModified: number;
}

function decodeFile(stored: StoredFile): File {
  const binary = atob(stored.dataB64);
  const bytes = new Uint8Array(binary.length);
  for (let i = 0; i < binary.length; i++) bytes[i] = binary.charCodeAt(i);
  return new File([bytes], stored.name, { type: stored.mimeType, lastModified: stored.lastModified });
}

export function readQuickSendDraft(): QuickSendDraft {
  const draft: QuickSendDraft = { text: '', target: null, launch: null, files: [] };
  try {
    const saved: unknown = JSON.parse(localStorage.getItem(DRAFT_KEY) ?? 'null');
    if (saved && typeof saved === 'object') {
      const { text, target, launch } = saved as Record<string, unknown>;
      if (typeof text === 'string') draft.text = text;
      if (typeof target === 'string') draft.target = target;
      if (launch && typeof launch === 'object') {
        const { key, settings } = launch as Record<string, unknown>;
        if (typeof key === 'string' && settings && typeof settings === 'object') draft.launch = { key, settings };
      }
    }
    const files: unknown = JSON.parse(localStorage.getItem(DRAFT_FILES_KEY) ?? '[]');
    if (Array.isArray(files)) {
      draft.files = files
        .filter((file): file is StoredFile => !!file && typeof file.name === 'string' && typeof file.mimeType === 'string' && typeof file.dataB64 === 'string')
        .map(decodeFile);
    }
  } catch (err) {
    console.warn('quick send: discarding unreadable saved draft', err);
  }
  return draft;
}

// Everything but the attachments.
export function writeQuickSendDraft({ text, target, launch }: QuickSendDraft) {
  try {
    if (text === '' && target === null && launch === null) localStorage.removeItem(DRAFT_KEY);
    else localStorage.setItem(DRAFT_KEY, JSON.stringify({ text, target, launch }));
  } catch (err) {
    console.warn('quick send: could not save draft', err);
  }
}

// Encodings per File, so re-saving after a removal does not re-read the rest.
const encoded = new WeakMap<File, Promise<EncodedFile>>();
let filesWrite = 0;

// Saves the attachments; resolves false when they do not fit in storage (the
// saved list is then cleared). A later call supersedes one still encoding.
export async function writeQuickSendDraftFiles(files: File[]): Promise<boolean> {
  const write = ++filesWrite;
  if (files.length === 0) {
    try { localStorage.removeItem(DRAFT_FILES_KEY); } catch { /* storage unavailable */ }
    return true;
  }
  if (files.reduce((sum, file) => sum + file.size, 0) > DRAFT_FILES_MAX_BYTES) {
    try { localStorage.removeItem(DRAFT_FILES_KEY); } catch { /* storage unavailable */ }
    return false;
  }
  let stored: StoredFile[];
  try {
    stored = await Promise.all(files.map(async (file) => {
      let pending = encoded.get(file);
      if (!pending) {
        pending = encodeFile(file);
        encoded.set(file, pending);
      }
      return { ...(await pending), lastModified: file.lastModified };
    }));
  } catch (err) {
    console.warn('quick send: could not read attachments to save', err);
    return false;
  }
  if (write !== filesWrite) return true;
  try {
    localStorage.setItem(DRAFT_FILES_KEY, JSON.stringify(stored));
    return true;
  } catch (err) {
    console.warn('quick send: attachments do not fit in storage', err);
    try { localStorage.removeItem(DRAFT_FILES_KEY); } catch { /* storage unavailable */ }
    return false;
  }
}

function encodeFile(file: File): Promise<EncodedFile> {
  return new Promise((resolve, reject) => {
    const reader = new FileReader();
    reader.onerror = () => reject(reader.error ?? new Error(`Could not read ${file.name}`));
    reader.onload = () => {
      const url = String(reader.result);
      resolve({ name: file.name, mimeType: file.type, dataB64: url.slice(url.indexOf(',') + 1) });
    };
    reader.readAsDataURL(file);
  });
}
