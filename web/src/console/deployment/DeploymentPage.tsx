import { useCallback, useState } from 'react';
import { useNavigate, useParams } from 'react-router';
import { Alert } from '../../components/Alert';
import { Button } from '../../components/Button';
import { PageHeading } from '../../components/PageHeading';
import { PageWidth } from '../../components/PageWidth';
import { Loading } from '../../components/Spinner';
import { ComponentDrawer } from './ComponentDrawer';
import { DeploymentList } from './DeploymentList';
import { DeploymentMap } from './DeploymentMap';
import { useDeployment } from './useDeployment';

type View = 'Map' | 'List';

// The map needs room; a narrow screen starts with the list.
const initialView = (): View => (window.matchMedia('(max-width: 767px)').matches ? 'List' : 'Map');

function ViewToggle({ view, onChange }: Readonly<{ view: View; onChange: (view: View) => void }>) {
  return (
    <fieldset className="mb-4 flex gap-1">
      <legend className="sr-only">View</legend>
      {(['Map', 'List'] as const).map((v) => (
        <Button key={v} variant={v === view ? 'primary' : 'secondary'} className="!h-8 !px-3 !text-[13px]" aria-pressed={v === view} onClick={() => onChange(v)}>
          {v}
        </Button>
      ))}
    </fieldset>
  );
}

/** The platform's components and their states, polled; `/deployment/<id>` opens one's details. */
export function DeploymentPage() {
  const { id } = useParams();
  const navigate = useNavigate();
  const { deployment, error } = useDeployment();
  const nodes = deployment?.nodes ?? [];
  const nameOf = (nodeId: string) => nodes.find((n) => n.id === nodeId)?.displayName ?? nodeId;
  const close = useCallback(() => void navigate('/deployment'), [navigate]);
  const [view, setView] = useState(initialView);

  return (
    <PageWidth wide>
      <PageHeading title="Deployment" lead="The components of the platform and their states. Refreshed every five seconds." />
      {error && <Alert tone="error">{error}</Alert>}
      {!deployment && !error && <Loading />}
      {deployment && (
        <>
          <ViewToggle view={view} onChange={setView} />
          {view === 'Map' ? <DeploymentMap deployment={deployment} /> : <DeploymentList nodes={nodes} nameOf={nameOf} />}
        </>
      )}
      {id && <ComponentDrawer key={id} id={id} node={nodes.find((n) => n.id === id)} nameOf={nameOf} onClose={close} />}
    </PageWidth>
  );
}
