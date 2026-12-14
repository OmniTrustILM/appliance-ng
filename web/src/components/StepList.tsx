import { Spinner } from './Spinner';

export type StepState = 'done' | 'current' | 'pending';

/** The state of the step at index when the step at current is the one under way. */
export function stateOf(index: number, current: number): StepState {
  if (index < current) return 'done';
  return index === current ? 'current' : 'pending';
}

const stateText: Record<StepState, string> = { done: 'done', current: 'in progress', pending: 'not started' };

const MARKER = 'grid size-[22px] flex-none place-items-center rounded-full';

/** A tick for a done step, a spinner for the current one and an empty dot for one still to come. */
function Marker({ state }: Readonly<{ state: StepState }>) {
  if (state === 'done') {
    return <span aria-hidden="true" className={`${MARKER} bg-success text-xs font-bold text-surface-raised`}>✓</span>;
  }
  if (state === 'current') return <span className={MARKER}><Spinner /></span>;
  return <span aria-hidden="true" className={`${MARKER} border-2 border-border`} />;
}

/** An ordered list of steps with a marker for each; a step may carry a note below its label. */
export function StepList({ steps }: Readonly<{ steps: { label: string; state: StepState; note?: string }[] }>) {
  return (
    <ol className="m-0 mb-2 list-none p-0">
      {steps.map(({ label, state, note }) => (
        <li key={label} aria-current={state === 'current' ? 'step' : undefined} className="flex items-start gap-3 py-2 text-sm">
          <Marker state={state} />
          <div className="min-w-0 [overflow-wrap:anywhere]">
            {label}
            <span className="sr-only">, {stateText[state]}</span>
            {note && <p className="mt-0.5 text-content-muted">{note}</p>}
          </div>
        </li>
      ))}
    </ol>
  );
}
