// SPDX-License-Identifier: BSD-3-Clause
// No field values live here. This gate only tracks the lifetime of an in-flight form action.
export function createProfileActionGate() {
  let generation = 0, pending = null;
  return {
    begin(scope) {
      if (pending) return null;
      pending = { generation, scope };
      return pending;
    },
    current(action, scope) {
      return pending === action && action?.generation === generation && action.scope === scope;
    },
    invalidate() { generation++; },
    finish(action) {
      if (pending !== action) return false;
      pending = null;
      return true;
    },
  };
}
