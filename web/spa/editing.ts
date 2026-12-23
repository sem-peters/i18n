// The inline-editing state machine for the translation table (P2-010,
// requirements API-008, CLT-003, CLT-006). It is a pure reducer so the
// API-008 client behavior is unit-testable without a DOM:
//
//   - Every save carries a caller-generated ULID idempotency key and the
//     baseVersion optimistic-concurrency precondition.
//   - A network failure (outcome unknown) retains the EXACT key and payload:
//     "Retry" with an unchanged draft resends the identical request, so a
//     commit that actually landed replays instead of duplicating (API-008
//     recovery). A CHANGED draft is a new intentional write and generates a
//     fresh key — a changed payload must never reuse the old key (that is
//     the payload-mismatch 409 the server rejects).
//   - 409 revision_conflict and 409 idempotency_payload_mismatch surface an
//     explicit, accessible conflict state with deliberate resolution actions
//     (reload latest / overwrite with a fresh key / save as a new edit).
//   - 410 idempotency_key_expired surfaces an explicit expired state: the
//     write was NOT applied and is never silently re-executed; only a fresh
//     key may proceed.
//
// Round-1 review dispositions (ADR-0041):
//   - MAJOR-1: 'begin' is guarded to the idle state only — it can never
//     interrupt an in-flight save or an open conflict; 'cancel' is guarded
//     against the saving state so a session's outcome is never orphaned.
//   - The draft lives in the editor component's local state (performance:
//     keystrokes never re-render the grid); the machine carries the draft
//     only inside save actions and post-save states. 'editing'.draft is the
//     editor's INITIAL value (from begin/restart), not a live tracking
//     field — the former retainedKey field was dead and is removed.
//
// Fresh ULIDs are supplied inside actions (save.freshKey, overwrite.freshKey)
// so the reducer stays pure and deterministic under test.

import { ApiError } from './api';

export type ConflictCode = 'revision_conflict' | 'idempotency_payload_mismatch';

export type EditState =
  | { status: 'idle'; notice: string | null }
  | {
      status: 'editing';
      key: string;
      locale: string;
      baseVersion: number;
      /** draft is the editor's INITIAL value; live edits stay editor-local. */
      draft: string;
      errorMessage: string | null;
    }
  | {
      status: 'saving';
      key: string;
      locale: string;
      draft: string;
      baseVersion: number;
      idempotencyKey: string;
    }
  | {
      status: 'retryable';
      key: string;
      locale: string;
      draft: string;
      baseVersion: number;
      idempotencyKey: string;
      message: string;
    }
  | {
      status: 'conflict';
      key: string;
      locale: string;
      draft: string;
      baseVersion: number;
      code: ConflictCode;
      message: string;
    }
  | {
      status: 'expired';
      key: string;
      locale: string;
      draft: string;
      baseVersion: number;
      message: string;
    };

export type EditAction =
  | {
      type: 'begin';
      key: string;
      locale: string;
      baseVersion: number;
      currentValue: string | null;
    }
  | { type: 'save'; freshKey: string; draft: string }
  | { type: 'save-succeeded'; replayed: boolean }
  | {
      type: 'save-failed';
      failure: {
        kind:
          | 'network'
          | 'revision_conflict'
          | 'payload_mismatch'
          | 'expired'
          | 'other';
        message: string;
      };
    }
  | { type: 'restart' }
  | { type: 'overwrite'; freshKey: string; baseVersion: number }
  | { type: 'reload-latest' }
  | { type: 'cancel' };

export const IDLE: EditState = { status: 'idle', notice: null };

export function editingReducer(
  state: EditState,
  action: EditAction,
): EditState {
  switch (action.type) {
    case 'begin':
      // MAJOR-1: begin is only valid from idle. It can never interrupt an
      // in-flight save, an open editor, or an unresolved conflict.
      if (state.status !== 'idle') {
        return state;
      }
      return {
        status: 'editing',
        key: action.key,
        locale: action.locale,
        baseVersion: action.baseVersion,
        draft: action.currentValue ?? '',
        errorMessage: null,
      };

    case 'save':
      if (state.status === 'editing') {
        return {
          status: 'saving',
          key: state.key,
          locale: state.locale,
          draft: action.draft,
          baseVersion: state.baseVersion,
          idempotencyKey: action.freshKey,
        };
      }
      if (state.status === 'retryable') {
        // An UNCHANGED draft retries the identical request (same key, same
        // payload) so a landed commit replays. A CHANGED draft is a new
        // intentional write and must generate a fresh key.
        const unchanged = action.draft === state.draft;
        return {
          status: 'saving',
          key: state.key,
          locale: state.locale,
          draft: action.draft,
          baseVersion: state.baseVersion,
          idempotencyKey: unchanged ? state.idempotencyKey : action.freshKey,
        };
      }
      return state;

    case 'save-succeeded':
      if (state.status !== 'saving') {
        return state;
      }
      return {
        status: 'idle',
        notice: action.replayed
          ? 'Saved — the server replayed the recorded result; no duplicate write occurred.'
          : 'Saved.',
      };

    case 'save-failed':
      if (state.status !== 'saving') {
        return state;
      }
      switch (action.failure.kind) {
        case 'network':
          return {
            status: 'retryable',
            key: state.key,
            locale: state.locale,
            draft: state.draft,
            baseVersion: state.baseVersion,
            idempotencyKey: state.idempotencyKey,
            message: action.failure.message,
          };
        case 'revision_conflict':
          return {
            status: 'conflict',
            key: state.key,
            locale: state.locale,
            draft: state.draft,
            baseVersion: state.baseVersion,
            code: 'revision_conflict',
            message: action.failure.message,
          };
        case 'payload_mismatch':
          return {
            status: 'conflict',
            key: state.key,
            locale: state.locale,
            draft: state.draft,
            baseVersion: state.baseVersion,
            code: 'idempotency_payload_mismatch',
            message: action.failure.message,
          };
        case 'expired':
          return {
            status: 'expired',
            key: state.key,
            locale: state.locale,
            draft: state.draft,
            baseVersion: state.baseVersion,
            message: action.failure.message,
          };
        case 'other':
          return {
            status: 'editing',
            key: state.key,
            locale: state.locale,
            baseVersion: state.baseVersion,
            draft: state.draft,
            errorMessage: action.failure.message,
          };
      }
      return state;

    case 'restart':
      // Conflict/expired resolution: keep the draft but drop every retained
      // credential — the next save generates a fresh ULID.
      if (state.status === 'conflict' || state.status === 'expired') {
        return {
          status: 'editing',
          key: state.key,
          locale: state.locale,
          baseVersion: state.baseVersion,
          draft: state.draft,
          errorMessage: null,
        };
      }
      return state;

    case 'overwrite':
      // Deliberate overwrite after a revision conflict: a NEW intentional
      // write with a fresh key against the latest server revision.
      if (state.status === 'conflict') {
        return {
          status: 'saving',
          key: state.key,
          locale: state.locale,
          draft: state.draft,
          baseVersion: action.baseVersion,
          idempotencyKey: action.freshKey,
        };
      }
      return state;

    case 'reload-latest':
      if (state.status === 'conflict') {
        return { status: 'idle', notice: 'Reloaded the latest server value.' };
      }
      return state;

    case 'cancel':
      // MAJOR-1: a saving session cannot be cancelled — its outcome must be
      // reported (the UI also disables Cancel while saving).
      if (state.status === 'saving') {
        return state;
      }
      return IDLE;

    default:
      return state;
  }
}

/** classifySaveFailure maps a caught save error onto the reducer failure. */
export function classifySaveFailure(error: unknown): {
  kind:
    'network' | 'revision_conflict' | 'payload_mismatch' | 'expired' | 'other';
  message: string;
} {
  if (error instanceof ApiError) {
    if (error.status === 409 && error.code === 'revision_conflict') {
      return { kind: 'revision_conflict', message: error.message };
    }
    if (error.status === 409 && error.code === 'idempotency_payload_mismatch') {
      return { kind: 'payload_mismatch', message: error.message };
    }
    if (error.status === 410 && error.code === 'idempotency_key_expired') {
      return { kind: 'expired', message: error.message };
    }
    return { kind: 'other', message: error.message };
  }
  if (error instanceof Error) {
    // A fetch rejection (TypeError), a request timeout (TimeoutError), or any
    // non-API failure: the outcome is unknown, so the request is retryable
    // with the same key.
    return { kind: 'network', message: error.message };
  }
  return {
    kind: 'network',
    message: 'the request failed before a response arrived',
  };
}
