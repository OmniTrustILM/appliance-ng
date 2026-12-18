import type { components } from '../../api/schema';
import { badgeTones } from '../../components/Badge';
import { cx } from '../../components/cx';

export type ComponentState = components['schemas']['ComponentState'];

const marks: Record<ComponentState, { tone: keyof typeof badgeTones; icon: string; word: string }> = {
  ready: { tone: 'ok', icon: '✓', word: 'Ready' },
  waiting: { tone: 'wait', icon: '◐', word: 'Waiting' },
  failed: { tone: 'bad', icon: '✕', word: 'Failed' },
};

/** The state of a component as an icon and a word, so that it never rests on colour alone. */
export function StateMark({ state }: Readonly<{ state: ComponentState }>) {
  const { tone, icon, word } = marks[state];
  return (
    <span className={cx('inline-flex items-center gap-1.5 rounded-full px-2.5 py-0.5 text-xs font-semibold', badgeTones[tone])}>
      <span aria-hidden="true">{icon}</span>
      {word}
    </span>
  );
}
