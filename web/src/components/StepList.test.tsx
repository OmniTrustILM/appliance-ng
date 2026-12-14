import { render, screen } from '@testing-library/react';
import { describe, expect, it } from 'vitest';
import { StepList } from './StepList';

describe('StepList', () => {
  it('names the state of each step for screen readers', () => {
    render(
      <StepList
        steps={[
          { label: 'First', state: 'done' },
          { label: 'Second', state: 'current' },
          { label: 'Third', state: 'pending' },
        ]}
      />,
    );
    const [first, second, third] = screen.getAllByRole('listitem');
    expect(first).toHaveTextContent('First, done');
    expect(second).toHaveTextContent('Second, in progress');
    expect(third).toHaveTextContent('Third, not started');
  });
});
