import { useMemo, useState } from 'react';
import { compareInlineArtifacts, type InlineSide } from '../artifactInlineDiff';
import { ARTIFACT_PREVIEW_SANDBOX } from '../artifacts';

const unavailable = {
  invalid: 'The data-tandem-diff markers must be unique, non-nested lowercase slugs on prose blocks or figures.',
  unmarked: 'Both revisions need marked prose blocks or figures to compare inline.',
  unshared: 'These revisions have no data-tandem-diff markers in common.',
};

export function ArtifactInlineDiff({ before, after, beforeLabel, afterLabel }: {
  before: string;
  after: string;
  beforeLabel: string;
  afterLabel: string;
}) {
  const comparison = useMemo(() => compareInlineArtifacts(before, after), [before, after]);
  const [selectedSide, setSelectedSide] = useState<InlineSide>();
  const onlyBefore = !('unavailable' in comparison) && comparison.afterCount === 0 && comparison.beforeCount > 0;
  const side = selectedSide ?? (onlyBefore ? 'before' : 'after');
  const srcDoc = useMemo(() => 'unavailable' in comparison ? undefined : comparison.render(side), [comparison, side]);
  if ('unavailable' in comparison) return (
    <p className="artifact-inline-notice" role="status">{unavailable[comparison.unavailable]} Use Side by side instead.</p>
  );
  const count = side === 'after' ? comparison.afterCount : comparison.beforeCount;
  const sideLabel = side === 'after' ? 'After' : 'Before';
  return (
    <div className="artifact-inline-diff">
      <div className="artifact-inline-toolbar">
        <div className="artifact-inline-controls" role="group" aria-label="Inline revision">
          <button type="button" className="artifact-page-back" aria-pressed={side === 'before'} onClick={() => setSelectedSide('before')}>Before</button>
          <button type="button" className="artifact-page-back" aria-pressed={side === 'after'} onClick={() => setSelectedSide('after')}>After</button>
        </div>
        <p className="artifact-inline-notice" role="status">
          {count > 0
            ? side === 'after' ? 'Green outlines: added. Blue: edited.' : 'Dashed amber outlines: removed. Blue: before the edit.'
            : 'No marked changes in this view.'}
          {' '}{comparison.hasChangedFigure && 'Switch between Before and After to inspect edited figures. '}
          Changes outside marked blocks, including page-wide styles and script output, are not tracked.
        </p>
      </div>
      <iframe key={side} className="artifact-inline-frame" title={`${sideLabel} · ${side === 'after' ? afterLabel : beforeLabel}`} sandbox={ARTIFACT_PREVIEW_SANDBOX} srcDoc={srcDoc} />
    </div>
  );
}
