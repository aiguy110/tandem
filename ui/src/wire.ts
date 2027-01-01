// The protocol with the daemon. Its types are generated from Go (wire.gen.ts);
// this file only names parts of them. To change one, change the Go type and run
// `go generate ./internal/wire`.

import type * as gen from './wire.gen';
import type { ClientMsg, PromptBlock, ServerMsg, SessionEvent } from './wire.gen';

export * from './wire.gen';

type Command<T extends ClientMsg['t']> = Extract<ClientMsg, { t: T }>;
type Reply<T extends ServerMsg['t']> = Extract<ServerMsg, { t: T }>;
type Event<K extends SessionEvent['kind']> = Extract<SessionEvent, { kind: K }>;
// What the caller of a command supplies: the store adds the rest.
type CommandInput<T extends ClientMsg['t'], K extends PropertyKey = never> = Omit<Command<T>, 't' | 'corrId' | 'hostId' | K>;
type ReplyBody<T extends ServerMsg['t']> = Omit<Reply<T>, 't' | 'corrId' | 'hostId'>;

export type ImageAssetRef = Omit<Extract<PromptBlock, { type: 'image' }>, 'type'>;

export type ElicitationContent = NonNullable<Command<'elicitation_response'>['content']>;
export type ElicitationResolution = Event<'elicitation_resolved'>['resolution'];

// One revision in an artifact's history.
export type ArtifactRevisionInfo = NonNullable<Reply<'artifact_revisions'>['revisions']>[number];

export type AttentionUpdate = CommandInput<'attention_update', 'notificationId'>;

// The measures alone, without the billing category they are for.
export type InferenceUsageCounts = Omit<gen.InferenceUsageCounts, 'billing'>;
export type InferenceBilling = Reply<'inference_usage'>['usage']['rows'][number]['billing'];
export type InferenceUsageDays = Command<'inference_usage'>['days'];
export type InferenceUsageGrouping = Command<'inference_usage'>['groupBy'];

export type PaddlerCreateInput = CommandInput<'paddler_create'>;
export type PaddlerAction = Command<'paddler_action'>['action'];
export type TriggerActionVerb = Command<'trigger_action'>['action'];
export type TelegramAdminAction = CommandInput<'telegram_admin', 'slug'>;
export type PeopleAdminAction = CommandInput<'people_admin', 'slug'>;
export type DashboardAccessAction = CommandInput<'dashboard_access', 'slug'>;
export type DashboardLevel = NonNullable<Command<'dashboard_access'>['dashboardLevel']>;

export type DashboardRead = Omit<Command<'dashboard_read'>, 't' | 'corrId'>;
export type DashboardWrite = Omit<Command<'dashboard_write'>, 't' | 'corrId'>;
export type DashboardSpawn = Omit<Command<'dashboard_spawn'>, 't' | 'corrId'>;
export type DashboardSpawnPhase = Reply<'dashboard_spawn_progress'>['phase'];

// Whom an invite reaches: a session or a paddler.
export type InviteAgent = { sessionId: string } | { slug: string };
export type InviteTerms = Pick<Command<'invite_create'>, 'budgetIn' | 'budgetOut' | 'lifetimeSec'>;
export type CreatedInvite = ReplyBody<'invite_create'>;
export type CreatedPairing = ReplyBody<'host_pair_create'>;
export type HostLinkList = Required<ReplyBody<'host_links'>>;

export type AgentDistributions = Omit<ReplyBody<'agent_distributions'>, 'adapters' | 'error'> & { adapters: NonNullable<Reply<'agent_distributions'>['adapters']> };
