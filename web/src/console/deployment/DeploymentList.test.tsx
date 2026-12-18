import { render, screen, within } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { describe, expect, it } from 'vitest';
import { DeploymentList } from './DeploymentList';
import { nodes } from './fixtures';

const nameOf = (id: string) => nodes.find((n) => n.id === id)?.displayName ?? id;

function renderList() {
  render(<MemoryRouter><DeploymentList nodes={nodes} nameOf={nameOf} /></MemoryRouter>);
}

describe('DeploymentList', () => {
  it('lists each component with its kind, state word and problem', () => {
    renderList();
    const rows = screen.getAllByRole('row').slice(1);
    expect(rows.map((r) => within(r).getAllByRole('cell')[0].textContent)).toEqual(['Traefik', 'ILM', 'core', 'PostgreSQLexternal', 'Keystore']);
    const keystore = rows[4];
    expect(within(keystore).getByText('Connector')).toBeInTheDocument();
    expect(within(keystore).getByText('Failed')).toBeInTheDocument();
    expect(within(keystore).getByText('ILM refused the registration')).toBeInTheDocument();
    expect(within(rows[0]).getByText('Ready')).toBeInTheDocument();
  });

  it('names the failed component a waiting one waits for', () => {
    renderList();
    const core = screen.getByRole('link', { name: 'core' }).closest('tr') as HTMLElement;
    expect(within(core).getByText('Waiting')).toBeInTheDocument();
    expect(within(core).getByText('waiting for PostgreSQL')).toBeInTheDocument();
  });

  it('links each component to its details, but not the ILM box', () => {
    renderList();
    expect(screen.getByRole('link', { name: 'Keystore' })).toHaveAttribute('href', '/deployment/keystore');
    expect(screen.getByRole('link', { name: 'core' })).toHaveAttribute('href', '/deployment/ilm-core');
    expect(screen.queryByRole('link', { name: 'ILM' })).not.toBeInTheDocument();
  });

  it('shows a degraded component with its ready replicas', () => {
    const rabbitmq = { id: 'rabbitmq', displayName: 'RabbitMQ', kind: 'service', state: 'degraded', ready: 2, desired: 3, external: false } as const;
    render(<MemoryRouter><DeploymentList nodes={[rabbitmq]} nameOf={nameOf} /></MemoryRouter>);
    const row = screen.getAllByRole('row')[1];
    expect(within(row).getByText('Degraded')).toBeInTheDocument();
    expect(within(row).getByText('2/3 ready')).toBeInTheDocument();
  });
});
