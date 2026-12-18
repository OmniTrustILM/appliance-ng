import { render, screen } from '@testing-library/react';
import { describe, expect, it } from 'vitest';
import { StateMark } from './StateMark';

describe('StateMark', () => {
  it.each([
    ['ready', 'Ready', '✓'],
    ['waiting', 'Waiting', '◐'],
    ['failed', 'Failed', '✕'],
  ] as const)('shows %s as an icon and a word', (state, word, icon) => {
    render(<StateMark state={state} />);
    const mark = screen.getByText(word);
    expect(mark).toHaveTextContent(`${icon}${word}`);
    expect(screen.getByText(icon)).toHaveAttribute('aria-hidden', 'true');
  });
});
