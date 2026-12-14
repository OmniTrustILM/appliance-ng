import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { setCsrfToken } from '../api/client';
import { SetupFlow } from './SetupFlow';
import { stubApi } from './test-utils';

afterEach(() => {
  vi.unstubAllGlobals();
  setCsrfToken(undefined);
});

describe('SetupFlow', () => {
  it('starts at the code page without a session', async () => {
    stubApi({ 'GET /appliance/api/v1/setup/state': [200, { step: 'code' }] });
    render(<SetupFlow />);
    expect(await screen.findByRole('heading', { name: 'Enter the setup code' })).toBeInTheDocument();
    expect(screen.getAllByRole('listitem')[0]).toHaveAttribute('aria-current', 'step');
  });

  it('resumes at the choice after the code', async () => {
    stubApi({ 'GET /appliance/api/v1/setup/state': [200, { step: 'mode', csrfToken: 't' }] });
    render(<SetupFlow />);
    expect(await screen.findByRole('heading', { name: 'What do you want to set up?' })).toBeInTheDocument();
    expect(screen.getAllByRole('listitem')[1]).toHaveAttribute('aria-current', 'step');
  });

  it('resumes at the step the server reports and restores the CSRF token', async () => {
    const { mock } = stubApi({
      'GET /appliance/api/v1/setup/state': [200, { step: 'node', csrfToken: 'tok-9' }],
      'GET /appliance/api/v1/setup/dhcp': [200, {}],
      'PUT /appliance/api/v1/setup/node': [204],
    });
    render(<SetupFlow />);
    expect(await screen.findByRole('heading', { name: 'Node settings' })).toBeInTheDocument();
    expect(screen.getAllByRole('listitem')[4]).toHaveAttribute('aria-current', 'step');
    await userEvent.type(screen.getByLabelText('Host name'), 'node1.example.com');
    await userEvent.type(screen.getByLabelText('DNS servers'), '9.9.9.9');
    await userEvent.click(screen.getByRole('button', { name: 'Continue' }));
    expect(await screen.findByRole('heading', { name: 'Review' })).toBeInTheDocument();
    const put = mock.mock.calls.find(([r]) => r.method === 'PUT')![0];
    expect(put.headers.get('X-CSRF-Token')).toBe('tok-9');
  });

  it('walks from the code to the applying page', async () => {
    stubApi({
      'GET /appliance/api/v1/setup/state': [200, { step: 'code' }],
      'POST /appliance/api/v1/setup/code': [200, { csrfToken: 'tok-1' }],
      'PUT /appliance/api/v1/setup/mode': [204],
      'PUT /appliance/api/v1/setup/admin': [204],
      'POST /appliance/api/v1/setup/totp': [200, { seed: 'JBSWY3DPEHPK3PXP', otpauthUrl: 'otpauth://totp/x?secret=JBSWY3DPEHPK3PXP' }],
      'POST /appliance/api/v1/setup/totp/confirm': [204],
      'GET /appliance/api/v1/setup/dhcp': [200, { hostName: 'node1.example.com', address: '192.168.1.20/24', dns: ['192.168.1.1'] }],
      'PUT /appliance/api/v1/setup/node': [204],
      'POST /appliance/api/v1/setup/apply': [202],
    });
    render(<SetupFlow />);
    await userEvent.type(await screen.findByLabelText('Setup code'), 'abcdefghjk');
    await userEvent.click(screen.getByRole('button', { name: 'Continue' }));
    await userEvent.click(await screen.findByRole('radio', { name: /Restore from a backup/ }));
    await userEvent.click(screen.getByRole('button', { name: 'Continue' }));
    await userEvent.type(await screen.findByLabelText('User name'), 'admin');
    await userEvent.type(screen.getByLabelText('Password'), 'correct horse battery');
    await userEvent.type(screen.getByLabelText('Confirm password'), 'correct horse battery');
    await userEvent.click(screen.getByRole('button', { name: 'Continue' }));
    await screen.findByDisplayValue('JBSWY3DPEHPK3PXP');
    await userEvent.type(screen.getByLabelText('Code from the authenticator'), '123456');
    await userEvent.click(screen.getByRole('button', { name: 'Continue' }));
    await screen.findByDisplayValue('node1.example.com');
    await userEvent.click(screen.getByRole('button', { name: 'Continue' }));
    expect(await screen.findByRole('heading', { name: 'Review' })).toBeInTheDocument();
    expect(screen.getByText('admin')).toBeInTheDocument();
    await userEvent.click(screen.getByRole('button', { name: 'Apply' }));
    expect(await screen.findByRole('link', { name: 'Open the console' })).toHaveAttribute('href', 'https://192.168.1.20:8443/');
    expect(screen.getAllByRole('listitem')[6]).toHaveAttribute('aria-current', 'step');
  });

  it('can go back from the review to the node settings with the saved answers', async () => {
    stubApi({
      'GET /appliance/api/v1/setup/state': [200, { step: 'node', csrfToken: 't' }],
      'GET /appliance/api/v1/setup/dhcp': [200, { hostName: 'node1.example.com', dns: ['9.9.9.9'] }],
      'PUT /appliance/api/v1/setup/node': [204],
    });
    render(<SetupFlow />);
    await screen.findByDisplayValue('node1.example.com');
    await userEvent.click(screen.getByRole('button', { name: 'Continue' }));
    await userEvent.click(await screen.findByRole('button', { name: 'Change the settings' }));
    expect(await screen.findByRole('heading', { name: 'Node settings' })).toBeInTheDocument();
  });

  it('goes back from the administrator to the choice with the earlier choice selected', async () => {
    stubApi({
      'GET /appliance/api/v1/setup/state': [200, { step: 'mode', csrfToken: 't' }],
      'PUT /appliance/api/v1/setup/mode': [204],
    });
    render(<SetupFlow />);
    await userEvent.click(await screen.findByRole('radio', { name: /Restore from a backup/ }));
    await userEvent.click(screen.getByRole('button', { name: 'Continue' }));
    await userEvent.click(await screen.findByRole('button', { name: 'Back' }));
    expect(await screen.findByRole('heading', { name: 'What do you want to set up?' })).toBeInTheDocument();
    expect(screen.getByRole('radio', { name: /Restore from a backup/ })).toBeChecked();
    await userEvent.click(screen.getByRole('radio', { name: /New appliance/ }));
    await userEvent.click(screen.getByRole('button', { name: 'Continue' }));
    expect(await screen.findByRole('heading', { name: 'Administrator' })).toBeInTheDocument();
  });

  it('changes the mode from the review and returns to the review', async () => {
    const { sent } = stubApi({
      'GET /appliance/api/v1/setup/state': [200, { step: 'node', csrfToken: 't' }],
      'GET /appliance/api/v1/setup/dhcp': [200, { hostName: 'node1.example.com', dns: ['9.9.9.9'] }],
      'PUT /appliance/api/v1/setup/node': [204],
      'PUT /appliance/api/v1/setup/mode': [204],
    });
    render(<SetupFlow />);
    await screen.findByDisplayValue('node1.example.com');
    await userEvent.click(screen.getByRole('button', { name: 'Continue' }));
    await userEvent.click(await screen.findByRole('button', { name: 'Change' }));
    await userEvent.click(await screen.findByRole('radio', { name: /Restore from a backup/ }));
    await userEvent.click(screen.getByRole('button', { name: 'Continue' }));
    expect(await screen.findByRole('heading', { name: 'Review' })).toBeInTheDocument();
    expect(screen.getByText('Restore from a backup')).toBeInTheDocument();
    expect(sent['PUT /appliance/api/v1/setup/mode']).toEqual([{ mode: 'restore' }]);
  });

  it('returns to the code page when the session ends', async () => {
    stubApi({
      'GET /appliance/api/v1/setup/state': [200, { step: 'admin', csrfToken: 't' }],
      'PUT /appliance/api/v1/setup/admin': [401, { code: 'unauthorized', message: 'x' }],
    });
    render(<SetupFlow />);
    await userEvent.type(await screen.findByLabelText('User name'), 'admin');
    await userEvent.type(screen.getByLabelText('Password'), 'correct horse battery');
    await userEvent.type(screen.getByLabelText('Confirm password'), 'correct horse battery');
    await userEvent.click(screen.getByRole('button', { name: 'Continue' }));
    expect(await screen.findByRole('heading', { name: 'Enter the setup code' })).toBeInTheDocument();
  });

  it('shows the applying page after a reload that reports applying', async () => {
    stubApi({ 'GET /appliance/api/v1/setup/state': [200, { step: 'applying' }] });
    render(<SetupFlow />);
    expect(await screen.findByRole('heading', { name: 'Installing' })).toBeInTheDocument();
  });

  it('shows the install page when the setup state is gone but the readiness answers', async () => {
    stubApi({
      'GET /appliance/api/v1/setup/state': [404, { code: 'not_found', message: 'x' }],
      'GET /appliance/api/v1/readiness': [200, { signIn: false, stage: 'bootstrapping' }],
    });
    render(<SetupFlow />);
    expect(await screen.findByRole('heading', { name: 'Installing' })).toBeInTheDocument();
    await vi.waitFor(() => {
      const kubernetes = screen.getAllByRole('listitem').find((li) => li.textContent?.startsWith('Starting Kubernetes'));
      expect(kubernetes).toHaveAttribute('aria-current', 'step');
    });
  });

  it('opens the console when the setup state is gone and the appliance is ready', async () => {
    const assign = vi.fn();
    vi.stubGlobal('location', { ...window.location, assign });
    stubApi({
      'GET /appliance/api/v1/setup/state': [404, { code: 'not_found', message: 'x' }],
      'GET /appliance/api/v1/readiness': [200, { signIn: true, stage: 'handover' }],
    });
    render(<SetupFlow />);
    await vi.waitFor(() => expect(assign).toHaveBeenCalledWith('/appliance/'));
  });

  it('shows a generic message when the appliance cannot be reached', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => { throw new TypeError('network'); }));
    render(<SetupFlow />);
    expect(await screen.findByRole('alert')).toHaveTextContent('cannot be reached');
  });
});
