'use client';

/**
 * Account picker for the action form.
 *
 * The fleet can hold hundreds of rows and only a fraction can act at any
 * moment, so this list shows ONLY authenticated accounts, makes search the
 * primary surface, and keeps the selected count visible while scrolling.
 *
 * The comment editor is a separate component: selection and writing are two
 * different decisions, and a textarea per selected account turned a 50-account
 * batch into a wall of forms. `CommentComposer` edits one account at a time and
 * can copy the current draft to the whole selection.
 */

import {
  Button,
  Input,
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
  Textarea,
} from '@smm/ui';
import { Search } from 'lucide-react';
import { useMemo, useState } from 'react';

import type { Account } from '@/lib/api';
import { useVirtualRowWindow } from '@/lib/hooks/use-virtual-window';

// One row height for every state: the window math is fixed-height, so a row
// that grows when selected would desync it.
const ROW_HEIGHT = 40;

export type AccountPickerProps = {
  accounts: Account[];
  selected: Record<string, boolean>;
  onToggle: (id: string) => void;
  onSelectAll: (ids: string[]) => void;
  onClear: () => void;
  query: string;
  onQuery: (q: string) => void;
  maxBatch: number;
  /** Accounts that already landed a comment on the target being written for. */
  commented?: Record<string, boolean>;
};

export function AccountPicker({
  accounts,
  selected,
  onToggle,
  onSelectAll,
  onClear,
  query,
  onQuery,
  maxBatch,
  commented,
}: AccountPickerProps) {
  const selectedIds = useMemo(
    () => accounts.filter((a) => selected[a.id]).map((a) => a.id),
    [accounts, selected],
  );
  // "Select N": the batch size typed by the operator, clamped to the cap.
  const [count, setCount] = useState('');
  // Which slice of the filtered list to pick. Default is uncommented: the
  // first thing an operator wants after opening a post is the accounts that
  // have not landed a comment on it yet.
  const [pickMode, setPickMode] = useState<'uncommented' | 'from_bottom' | 'random'>(
    'uncommented',
  );

  // Cities come from the accounts that can actually act, so the menu never
  // offers a city with zero selectable accounts. Selection is not dropped when
  // the filter changes: filtering narrows the list, not the batch.
  const cities = useMemo(
    () =>
      Array.from(
        new Set(accounts.map((a) => a.location?.trim()).filter((v): v is string => !!v)),
      ).sort((a, b) => a.localeCompare(b)),
    [accounts],
  );
  const [city, setCity] = useState('all');
  const activeCity = city === 'all' || cities.includes(city) ? city : 'all';

  const filtered = useMemo(() => {
    const q = query.trim().toLowerCase();
    return accounts.filter((a) => {
      if (activeCity !== 'all' && (a.location ?? '') !== activeCity) return false;
      if (!q) return true;
      return (
        a.username.toLowerCase().includes(q) ||
        (a.location ?? '').toLowerCase().includes(q)
      );
    });
  }, [accounts, activeCity, query]);

  const uncommented = useMemo(
    () => filtered.filter((a) => !commented?.[a.id]),
    [filtered, commented],
  );

  function applyPick() {
    const parsed = Number.parseInt(count, 10);
    const want = Math.min(Math.max(Number.isFinite(parsed) && parsed > 0 ? parsed : maxBatch, 1), maxBatch);
    let pool = filtered;
    if (pickMode === 'uncommented') pool = uncommented;
    if (pool.length === 0) return;
    let picks: Account[];
    if (pickMode === 'from_bottom') {
      picks = pool.slice(Math.max(0, pool.length - want));
    } else if (pickMode === 'random') {
      const shuffled = [...pool];
      for (let i = shuffled.length - 1; i > 0; i -= 1) {
        const j = Math.floor(Math.random() * (i + 1));
        const a = shuffled[i];
        const b = shuffled[j];
        if (a && b) {
          shuffled[i] = b;
          shuffled[j] = a;
        }
      }
      picks = shuffled.slice(0, want);
    } else {
      picks = pool.slice(0, want);
    }
    onSelectAll(picks.map((a) => a.id));
  }

  const { ref, slice, offset, total } = useAccountWindow(filtered.length);
  const overCap = selectedIds.length > maxBatch;

  return (
    <div className="space-y-2">
      <div className="grid gap-2 sm:grid-cols-[minmax(0,1fr)_170px]">
        <div className="relative">
          <Search className="pointer-events-none absolute left-2.5 top-1/2 size-4 -translate-y-1/2 text-muted-foreground" />
          <Input
            value={query}
            onChange={(e) => onQuery(e.target.value)}
            placeholder="Search by username or city"
            className="pl-9"
            aria-label="Search accounts"
            disabled={accounts.length === 0}
          />
        </div>
        <Select value={activeCity} onValueChange={setCity} disabled={accounts.length === 0}>
          <SelectTrigger aria-label="Filter accounts by city">
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="all">All cities</SelectItem>
            {cities.map((name) => (
              <SelectItem key={name} value={name}>
                {name}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
      </div>

      <div className="flex flex-wrap items-center justify-between gap-2 text-xs text-muted-foreground">
        <span>
          {accounts.length} ready
          {filtered.length !== accounts.length ? ` · ${filtered.length} match` : ''}
          <span className="mx-1.5 text-border">·</span>
          <span className={overCap ? 'font-medium text-destructive' : 'font-medium text-foreground'}>
            {selectedIds.length}
          </span>{' '}
          selected
          <span className="text-muted-foreground"> · max {maxBatch}</span>
        </span>
        <div className="flex items-center gap-1">
          <Input
            type="number"
            min={1}
            max={maxBatch}
            value={count}
            onChange={(e) => setCount(e.target.value)}
            onKeyDown={(e) => {
              if (e.key !== 'Enter') return;
              // The form submits on Enter; the count only picks accounts.
              e.preventDefault();
              applyPick();
            }}
            placeholder="N"
            aria-label="How many accounts to select"
            className="h-7 w-16 text-xs"
            disabled={filtered.length === 0}
          />
          <Select
            value={pickMode}
            onValueChange={(v) => setPickMode(v as typeof pickMode)}
          >
            <SelectTrigger className="h-7 w-40 text-xs" aria-label="Which accounts to pick">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="uncommented">Not commented yet</SelectItem>
              <SelectItem value="from_bottom">From the bottom</SelectItem>
              <SelectItem value="random">Random</SelectItem>
            </SelectContent>
          </Select>
          <Button
            type="button"
            variant="ghost"
            size="sm"
            onClick={applyPick}
            disabled={
              filtered.length === 0 ||
              !count.trim() ||
              (pickMode === 'uncommented' && uncommented.length === 0)
            }
            title={
              pickMode === 'uncommented'
                ? 'Pick N accounts that have not commented on this target yet'
                : pickMode === 'from_bottom'
                  ? 'Pick the last N accounts of the current filter'
                  : 'Pick N random accounts from the current filter'
            }
          >
            Pick
          </Button>
          <Button
            type="button"
            variant="ghost"
            size="sm"
            onClick={() => onSelectAll(filtered.slice(0, maxBatch).map((a) => a.id))}
            disabled={filtered.length === 0 || selectedIds.length >= maxBatch}
          >
            {filtered.length <= maxBatch ? `Select all ${filtered.length}` : `Select first ${maxBatch}`}
          </Button>
          <Button
            type="button"
            variant="ghost"
            size="sm"
            onClick={onClear}
            disabled={selectedIds.length === 0}
          >
            Clear
          </Button>
        </div>
      </div>

      {filtered.length === 0 ? (
        <p className="rounded-lg border border-border/60 p-3 text-sm text-muted-foreground">
          {accounts.length === 0
            ? 'No authenticated account on this platform. Finish a login on the Accounts page; only those can act.'
            : 'No account matches those filters. Try another city or username.'}
        </p>
      ) : (
        <div
          ref={ref}
          className="max-h-56 overflow-y-auto rounded-xl border border-border/60"
          role="group"
          aria-label="Authenticated accounts"
        >
          <div style={{ height: total, position: 'relative' }}>
            <div style={{ transform: `translateY(${offset}px)` }}>
              {slice.map((i) => {
                const a = filtered[i];
                if (!a) return null;
                const on = !!selected[a.id];
                const capped = !on && selectedIds.length >= maxBatch;
                return (
                  <label
                    key={a.id}
                    style={{ height: ROW_HEIGHT }}
                    className={`flex cursor-pointer items-center gap-2.5 border-b border-border/40 px-2.5 text-sm last:border-b-0 hover:bg-secondary/40 ${
                      on ? 'bg-primary/5' : ''
                    } ${capped ? 'cursor-not-allowed opacity-50' : ''}`}
                  >
                    <input
                      type="checkbox"
                      checked={on}
                      disabled={capped}
                      onChange={() => onToggle(a.id)}
                      aria-label={`Select @${a.username}`}
                      className="size-4 shrink-0 accent-primary"
                    />
                    <span className="min-w-0 flex-1 truncate font-medium">@{a.username}</span>
                    {commented?.[a.id] ? (
                      <span className="shrink-0 rounded-full bg-success/10 px-1.5 py-0.5 text-[10px] font-medium text-success">
                        commented
                      </span>
                    ) : null}
                    {a.location ? (
                      <span className="hidden max-w-[42%] truncate text-xs text-muted-foreground sm:inline">
                        {a.location}
                      </span>
                    ) : null}
                  </label>
                );
              })}
            </div>
          </div>
        </div>
      )}
    </div>
  );
}

/** Fixed-height windowing over the filtered list. */
function useAccountWindow(count: number) {
  const { ref, slice: windowSlice } = useVirtualRowWindow(ROW_HEIGHT);
  const { start, end, before, after } = windowSlice(count);
  const indices = [];
  for (let i = start; i < end; i += 1) indices.push(i);
  return { ref, slice: indices, offset: before, total: before + (end - start) * ROW_HEIGHT + after };
}

export type CommentComposerProps = {
  /** Only the selected accounts, in selection order. */
  accounts: Account[];
  text: Record<string, string>;
  onText: (id: string, value: string) => void;
  /** Copy the active draft to every selected account in one update. */
  onApplyAll: (value: string) => void;
  maxTextLen: number;
  placeholder: string;
  /** Accounts that already landed a comment on the target being written for. */
  commented?: Record<string, boolean>;
};

export function CommentComposer({
  accounts,
  text,
  onText,
  onApplyAll,
  maxTextLen,
  placeholder,
  commented,
}: CommentComposerProps) {
  if (accounts.length === 0) {
    return (
      <p className="rounded-lg border border-dashed border-border/70 p-3 text-sm text-muted-foreground">
        Select at least one account above to write a comment.
      </p>
    );
  }

  const draftCount = accounts.filter((a) => (text[a.id] ?? '').trim().length > 0).length;

  return (
    <div className="space-y-2">
      <div className="flex flex-wrap items-center justify-between gap-2 text-[11px] text-muted-foreground">
        <span>
          Blank uses the template pool. {draftCount} custom ·{' '}
          {accounts.length - draftCount} template.
        </span>
      </div>
      {/* Three cards per row on wide screens, scrolled inside the section: a
          50-account batch stays a fixed-height panel instead of a wall of
          textareas. */}
      <div
        className="grid max-h-80 grid-cols-1 gap-2 overflow-y-auto rounded-xl border border-border/60 bg-background/40 p-2 sm:grid-cols-2 lg:grid-cols-3 [scrollbar-width:thin]"
        role="group"
        aria-label="Comment drafts per account"
      >
        {accounts.map((a) => {
          const value = text[a.id] ?? '';
          const hasDraft = value.trim().length > 0;
          return (
            <div
              key={a.id}
              className={`rounded-lg border p-2 transition-colors ${
                hasDraft ? 'border-primary/30 bg-primary/5' : 'border-border/60'
              }`}
            >
              <div className="mb-1 flex items-center gap-1.5">
                <span className="min-w-0 flex-1 truncate text-xs font-medium">@{a.username}</span>
                {commented?.[a.id] ? (
                  <span className="shrink-0 rounded-full bg-success/10 px-1.5 py-0.5 text-[10px] font-medium text-success">
                    commented
                  </span>
                ) : null}
                <span
                  className={`shrink-0 text-[10px] ${hasDraft ? 'text-success' : 'text-muted-foreground'}`}
                >
                  {hasDraft ? 'custom' : 'template'}
                </span>
              </div>
              <Textarea
                rows={2}
                maxLength={maxTextLen}
                placeholder={placeholder}
                value={value}
                onChange={(e) => onText(a.id, e.target.value)}
                aria-label={`Comment for @${a.username}`}
              />
              {/* Counter and the copy-out sit under the field: three cards per
                  row leave the header too narrow for them. */}
              <div className="mt-1 flex items-center justify-between gap-1 text-[10px] text-muted-foreground">
                <span className="tabular-nums">
                  {value.length}/{maxTextLen}
                </span>
                {accounts.length > 1 ? (
                  <Button
                    type="button"
                    variant="ghost"
                    size="sm"
                    className="h-5 px-1 text-[10px]"
                    onClick={() => onApplyAll(value)}
                    disabled={!hasDraft}
                    title="Copy this draft to every selected account"
                  >
                    Apply to all
                  </Button>
                ) : null}
              </div>
            </div>
          );
        })}
      </div>
    </div>
  );
}
