import { fireEvent, render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { RestoreTestDialog } from './RestoreTestDialog';

afterEach(() => {
  vi.unstubAllGlobals();
});

describe('RestoreTestDialog', () => {
  it('cannot be cancelled while the restore test is being recorded', async () => {
    vi.stubGlobal('fetch', vi.fn(() => new Promise<Response>(() => undefined)));
    const onCancel = vi.fn();
    render(<RestoreTestDialog onRecorded={vi.fn()} onCancel={onCancel} />);
    await userEvent.click(screen.getByRole('button', { name: 'Record the test' }));

    const cancel = screen.getByRole('button', { name: 'Cancel' });
    expect(cancel).toBeDisabled();
    fireEvent(screen.getByRole('dialog'), new Event('cancel'));
    expect(onCancel).not.toHaveBeenCalled();
  });
});
