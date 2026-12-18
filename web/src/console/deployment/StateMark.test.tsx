import { render, screen } from '@testing-library/react';
import { describe, expect, it } from 'vitest';
import { Replicas, StateMark } from './StateMark';

describe('StateMark', () => {
  it.each([
    ['ready', 'Ready', '✓'],
    ['degraded', 'Degraded', '!'],
    ['waiting', 'Waiting', '◐'],
    ['failed', 'Failed', '✕'],
  ] as const)('shows %s as an icon and a word', (state, word, icon) => {
    render(<StateMark state={state} />);
    const mark = screen.getByText(word);
    expect(mark).toHaveTextContent(`${icon}${word}`);
    expect(screen.getByText(icon)).toHaveAttribute('aria-hidden', 'true');
  });

  it('counts the ready replicas of a component that should have several', () => {
    render(<Replicas ready={2} desired={3} />);
    expect(screen.getByText('2/3 ready')).toBeInTheDocument();
  });

  it.each([
    ['one replica', 1, 1],
    ['no count', undefined, undefined],
  ])('counts nothing for %s', (_, ready, desired) => {
    const { container } = render(<Replicas ready={ready} desired={desired} />);
    expect(container).toBeEmptyDOMElement();
  });
});
