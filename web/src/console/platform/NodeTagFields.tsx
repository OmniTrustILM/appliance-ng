import { Link } from 'react-router';
import type { components } from '../../api/schema';
import { INPUT } from '../../components/Field';

type NodeTagCount = components['schemas']['NodeTagCount'];
type TagWarning = components['schemas']['TagWarning'];

/** The node tag of each chosen connector by name; a connector without one runs on any node. */
export type ComponentTags = Record<string, string>;

const nodeCount = (n: number) => (n === 1 ? '1 node' : `${n} nodes`);

/** The warning for a connector placed with tag: no node has it, or the appliance says only one of several does. */
function warningOf(tag: string, nodeTags: readonly NodeTagCount[]): TagWarning | undefined {
  if (!tag) return undefined;
  const known = nodeTags.find((t) => t.tag === tag);
  return known ? known.warning : 'tagMatchesNoNode';
}

function TagWarningText({ tag, warning }: Readonly<{ tag: string; warning: TagWarning }>) {
  return (
    <p className="mt-1.5 text-[13px] text-warning">
      {warning === 'tagMatchesNoNode'
        ? <>No node has the tag {tag}, so the connector cannot start. Tag a node on the <Link className="text-brand hover:underline" to="/cluster">Cluster page</Link>.</>
        : <>Only one node has the tag {tag}: the connector stops while that node is down.</>}
    </p>
  );
}

type Props = Readonly<{
  chosen: readonly { name: string; title: string }[];
  tags: ComponentTags;
  nodeTags: readonly NodeTagCount[];
  error?: string;
  onChange: (tags: ComponentTags) => void;
}>;

/**
 * A choice per chosen connector of the nodes it runs on: any node, or the nodes with one of the cluster's tags. Shown
 * once a node has a tag or a connector is placed.
 */
export function NodeTagFields({ chosen, tags, nodeTags, error, onChange }: Props) {
  if (chosen.length === 0 || (nodeTags.length === 0 && !chosen.some((c) => tags[c.name]))) return null;
  return (
    <>
      <h2 className="mt-6 mb-1.5 text-lg font-semibold">Placement</h2>
      <p className="mb-4 text-content-muted">
        A connector runs on any node unless it is placed on the nodes with a tag, such as the nodes an HSM is attached to.
      </p>
      {error && <p className="mb-4 text-[13px] text-danger" role="alert">{error}</p>}
      {chosen.map(({ name, title }) => {
        const tag = tags[name] ?? '';
        const id = `node-tag-${name}`;
        const warning = warningOf(tag, nodeTags);
        return (
          <div key={name} className="mb-[18px]">
            <label htmlFor={id} className="mb-1.5 block text-sm font-medium">{title} runs on</label>
            <select id={id} name={`nodeTags.${name}`} className={INPUT} value={tag} onChange={(e) => onChange({ ...tags, [name]: e.target.value })}>
              <option value="">Any node</option>
              {nodeTags.map((t) => <option key={t.tag} value={t.tag}>Nodes tagged {t.tag} ({nodeCount(t.nodes)})</option>)}
              {tag && !nodeTags.some((t) => t.tag === tag) && <option value={tag}>Nodes tagged {tag} (no node)</option>}
            </select>
            {warning && <TagWarningText tag={tag} warning={warning} />}
          </div>
        );
      })}
    </>
  );
}
