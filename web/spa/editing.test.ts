import { describe, expect, it } from 'vitest';
import { ApiError } from './api';
import {
  classifySaveFailure,
  editingReducer,
  IDLE,
  type EditState,
} from './editing';

const FRESH_KEY = '01ARZ3NDEKTSV4RRFFQ69G5FAV';
const SECOND_KEY = '01BX5ZZKBKACTAV9WEVGEMMVRZ';

function editingState(
  overrides: Partial<Extract<EditState, { status: 'editing' }>> = {},
): EditState {
  return {
    status: 'editing',
    key: 'hello.world',
    locale: 'en',
    baseVersion: 1,
    draft: 'Hello',
    errorMessage: null,
    ...overrides,
  };
}

function savingState(draft = 'Hello'): EditState {
  return editingReducer(editingState(), {
    type: 'save',
    freshKey: FRESH_KEY,
    draft,
  });
}

describe('inline editing state machine (API-008)', () => {
  it('begin starts an edit from idle with the current value', () => {
    const state = editingReducer(IDLE, {
      type: 'begin',
      key: 'hello.world',
      locale: 'de',
      baseVersion: 3,
      currentValue: 'Hallo',
    });
    expect(state).toEqual({
      status: 'editing',
      key: 'hello.world',
      locale: 'de',
      baseVersion: 3,
      draft: 'Hallo',
      errorMessage: null,
    });
  });

  it('begin maps a missing value to an empty initial draft', () => {
    const state = editingReducer(IDLE, {
      type: 'begin',
      key: 'hello.world',
      locale: 'en',
      baseVersion: 0,
      currentValue: null,
    });
    expect(state.status === 'editing' && state.draft === '').toBe(true);
  });

  describe('MAJOR-1: begin is guarded to idle only', () => {
    const nonIdleStates: EditState[] = [
      editingState(),
      savingState(),
      {
        status: 'retryable',
        key: 'k',
        locale: 'en',
        draft: 'd',
        baseVersion: 1,
        idempotencyKey: FRESH_KEY,
        message: 'm',
      },
      {
        status: 'conflict',
        key: 'k',
        locale: 'en',
        draft: 'd',
        baseVersion: 1,
        code: 'revision_conflict',
        message: 'm',
      },
      {
        status: 'expired',
        key: 'k',
        locale: 'en',
        draft: 'd',
        baseVersion: 1,
        message: 'm',
      },
    ];
    it.each(nonIdleStates.map((s) => [s.status, s] as const))(
      'begin from %s is a no-op (never interrupts an in-flight session)',
      (_status, state) => {
        const next = editingReducer(state, {
          type: 'begin',
          key: 'other.key',
          locale: 'de',
          baseVersion: 0,
          currentValue: null,
        });
        expect(next).toBe(state);
      },
    );
  });

  it('save from editing carries the editor-local draft and a fresh key', () => {
    const state = editingReducer(editingState(), {
      type: 'save',
      freshKey: FRESH_KEY,
      draft: 'Typed locally',
    });
    expect(state.status).toBe('saving');
    if (state.status === 'saving') {
      expect(state.idempotencyKey).toBe(FRESH_KEY);
      expect(state.draft).toBe('Typed locally');
      expect(state.baseVersion).toBe(1);
    }
  });

  it('save-succeeded returns to idle with a saved notice', () => {
    const state = editingReducer(savingState(), {
      type: 'save-succeeded',
      replayed: false,
    });
    expect(state).toEqual({ status: 'idle', notice: 'Saved.' });
  });

  it('save-succeeded with replayed surfaces the no-duplicate-write notice', () => {
    const state = editingReducer(savingState(), {
      type: 'save-succeeded',
      replayed: true,
    });
    expect(state.status).toBe('idle');
    if (state.status === 'idle') {
      expect(state.notice).toContain('replayed');
      expect(state.notice).toContain('no duplicate write');
    }
  });

  it('a network failure retains the exact key and payload for retry', () => {
    const failed = editingReducer(savingState('Hello'), {
      type: 'save-failed',
      failure: { kind: 'network', message: 'fetch failed' },
    });
    expect(failed.status).toBe('retryable');
    if (failed.status !== 'retryable') {
      return;
    }
    expect(failed.idempotencyKey).toBe(FRESH_KEY);
    expect(failed.draft).toBe('Hello');

    // Retry with an UNCHANGED draft resends the identical request.
    const retried = editingReducer(failed, {
      type: 'save',
      freshKey: SECOND_KEY,
      draft: 'Hello',
    });
    expect(retried.status).toBe('saving');
    if (retried.status === 'saving') {
      expect(retried.idempotencyKey).toBe(FRESH_KEY);
      expect(retried.draft).toBe('Hello');
      expect(retried.baseVersion).toBe(1);
    }
  });

  it('a CHANGED draft after a network failure saves as a new write with a fresh key', () => {
    const failed = editingReducer(savingState('Hello'), {
      type: 'save-failed',
      failure: { kind: 'network', message: 'fetch failed' },
    });
    const resaved = editingReducer(failed, {
      type: 'save',
      freshKey: SECOND_KEY,
      draft: 'Changed',
    });
    expect(resaved.status).toBe('saving');
    if (resaved.status === 'saving') {
      // Never a payload-mismatch reuse: the changed payload gets a fresh key.
      expect(resaved.idempotencyKey).toBe(SECOND_KEY);
      expect(resaved.draft).toBe('Changed');
    }
  });

  it('a revision conflict surfaces the conflict state with the draft retained', () => {
    const conflicted = editingReducer(savingState(), {
      type: 'save-failed',
      failure: { kind: 'revision_conflict', message: 'revision conflict' },
    });
    expect(conflicted.status).toBe('conflict');
    if (conflicted.status === 'conflict') {
      expect(conflicted.code).toBe('revision_conflict');
      expect(conflicted.draft).toBe('Hello');
    }
  });

  it('overwrite after a conflict uses a fresh key and the latest base version', () => {
    const conflicted = editingReducer(savingState(), {
      type: 'save-failed',
      failure: { kind: 'revision_conflict', message: 'revision conflict' },
    });
    const overwritten = editingReducer(conflicted, {
      type: 'overwrite',
      freshKey: SECOND_KEY,
      baseVersion: 7,
    });
    expect(overwritten.status).toBe('saving');
    if (overwritten.status === 'saving') {
      expect(overwritten.idempotencyKey).toBe(SECOND_KEY);
      expect(overwritten.baseVersion).toBe(7);
      expect(overwritten.draft).toBe('Hello');
    }
  });

  it('reload-latest ends the conflict and notes the reload', () => {
    const conflicted = editingReducer(savingState(), {
      type: 'save-failed',
      failure: { kind: 'revision_conflict', message: 'revision conflict' },
    });
    const reloaded = editingReducer(conflicted, { type: 'reload-latest' });
    expect(reloaded.status).toBe('idle');
    if (reloaded.status === 'idle') {
      expect(reloaded.notice).toContain('Reloaded');
    }
  });

  it('a payload-mismatch 409 surfaces a conflict resolved by a fresh-key restart', () => {
    const conflicted = editingReducer(savingState(), {
      type: 'save-failed',
      failure: { kind: 'payload_mismatch', message: 'payload mismatch' },
    });
    expect(
      conflicted.status === 'conflict' &&
        conflicted.code === 'idempotency_payload_mismatch',
    ).toBe(true);

    const restarted = editingReducer(conflicted, { type: 'restart' });
    expect(restarted.status).toBe('editing');
    if (restarted.status === 'editing') {
      expect(restarted.draft).toBe('Hello');
      expect(restarted.errorMessage).toBeNull();
    }

    const resaved = editingReducer(restarted, {
      type: 'save',
      freshKey: SECOND_KEY,
      draft: 'Hello',
    });
    expect(
      resaved.status === 'saving' && resaved.idempotencyKey === SECOND_KEY,
    ).toBe(true);
  });

  it('a 410 expiry surfaces the expired state and is never silently retried', () => {
    const expired = editingReducer(savingState(), {
      type: 'save-failed',
      failure: { kind: 'expired', message: 'key expired' },
    });
    expect(expired.status).toBe('expired');

    // save is not a valid transition out of expired: no silent re-execution.
    const ignored = editingReducer(expired, {
      type: 'save',
      freshKey: SECOND_KEY,
      draft: 'Hello',
    });
    expect(ignored.status).toBe('expired');

    // Only an explicit restart (fresh key on the next save) or cancel exits.
    expect(editingReducer(expired, { type: 'restart' }).status).toBe('editing');
    expect(editingReducer(expired, { type: 'cancel' }).status).toBe('idle');
  });

  it('other failures return to editing with the error message', () => {
    const failed = editingReducer(savingState(), {
      type: 'save-failed',
      failure: { kind: 'other', message: 'permission denied' },
    });
    expect(failed.status).toBe('editing');
    if (failed.status === 'editing') {
      expect(failed.errorMessage).toBe('permission denied');
      expect(failed.draft).toBe('Hello');
    }
  });

  it('cancel returns to idle from any non-saving state', () => {
    expect(editingReducer(editingState(), { type: 'cancel' })).toEqual(IDLE);
    const conflicted = editingReducer(savingState(), {
      type: 'save-failed',
      failure: { kind: 'revision_conflict', message: 'c' },
    });
    expect(editingReducer(conflicted, { type: 'cancel' })).toEqual(IDLE);
  });

  it('MAJOR-1: cancel during saving is a no-op (the outcome must be reported)', () => {
    const saving = savingState();
    const next = editingReducer(saving, { type: 'cancel' });
    expect(next).toBe(saving);
  });
});

describe('classifySaveFailure', () => {
  it('maps contract error codes onto failure kinds', () => {
    expect(
      classifySaveFailure(new ApiError(409, 'revision_conflict', 'conflict'))
        .kind,
    ).toBe('revision_conflict');
    expect(
      classifySaveFailure(
        new ApiError(409, 'idempotency_payload_mismatch', 'mismatch'),
      ).kind,
    ).toBe('payload_mismatch');
    expect(
      classifySaveFailure(new ApiError(410, 'idempotency_key_expired', 'gone'))
        .kind,
    ).toBe('expired');
    expect(
      classifySaveFailure(new ApiError(403, 'permission_denied', 'denied'))
        .kind,
    ).toBe('other');
  });

  it('maps replayed recorded failures identically to first executions (MAJOR-2)', () => {
    const replayed = new ApiError(409, 'revision_conflict', 'replayed', {
      replayed: true,
    });
    expect(replayed.replayed).toBe(true);
    expect(classifySaveFailure(replayed).kind).toBe('revision_conflict');
    const replayedExpiry = new ApiError(
      410,
      'idempotency_key_expired',
      'gone',
      {
        replayed: true,
      },
    );
    expect(classifySaveFailure(replayedExpiry).kind).toBe('expired');
  });

  it('maps transport failures and timeouts onto the retryable network kind', () => {
    expect(classifySaveFailure(new TypeError('fetch failed')).kind).toBe(
      'network',
    );
    expect(
      classifySaveFailure(new DOMException('timed out', 'TimeoutError')).kind,
    ).toBe('network');
    expect(classifySaveFailure('string failure').kind).toBe('network');
  });
});
