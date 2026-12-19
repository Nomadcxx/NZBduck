import React, { useId } from 'react';
import { formatSpeed } from '../api';

interface SparklineProps {
  samples: number[];
  rateLimitBytes?: number;
  ariaLabel?: string;
}

export const Sparkline: React.FC<SparklineProps> = ({
  samples,
  rateLimitBytes = 0,
  ariaLabel,
}) => {
  const uid = useId().replace(/:/g, '');
  const gradId = `sp-grad-${uid}`;

  const data = samples.length >= 2 ? samples : [0, ...(samples.length === 1 ? samples : [0])];
  const latest = data[data.length - 1] || 0;
  const peak = Math.max(...data, 0);
  const scaleMax = Math.max(peak, rateLimitBytes > 0 ? rateLimitBytes * 1.1 : 0, 1024 * 1024);

  const vw = 360;
  const vh = 76;
  const padY = 6;
  const plotH = vh - padY * 2;
  const maxPoints = 60;
  const padded =
    data.length < maxPoints
      ? [...Array(maxPoints - data.length).fill(0), ...data]
      : data.slice(-maxPoints);

  const coords = padded.map((v, i) => {
    const x = (i / (padded.length - 1)) * vw;
    const ratio = Math.max(0, Math.min(1, v / scaleMax));
    const y = padY + plotH - ratio * plotH;
    return [x, y] as const;
  });

  const linePath = coords
    .map(([x, y], i) => `${i === 0 ? 'M' : 'L'}${x.toFixed(1)},${y.toFixed(1)}`)
    .join(' ');
  const areaPath = `${linePath} L${vw},${vh} L0,${vh} Z`;
  const [lastX, lastY] = coords[coords.length - 1];

  const limitY =
    rateLimitBytes > 0
      ? padY + plotH - Math.min(1, rateLimitBytes / scaleMax) * plotH
      : null;

  const isActive = latest > 0 || peak > 0;
  const strokeColor = isActive ? 'var(--status-downloading)' : 'var(--text-muted)';

  return (
    <div className="sparkline-frameless">
      <div className="sparkline-header tabular">
        <span>LAST 60 SAMPLES</span>
        <span>
          PEAK <strong style={{ color: 'var(--text-primary)' }}>{formatSpeed(peak)}</strong>
          {rateLimitBytes > 0 ? ` · CAP ${formatSpeed(rateLimitBytes)}` : ''}
        </span>
      </div>
      <svg
        className="sparkline-svg"
        viewBox={`0 0 ${vw} ${vh}`}
        preserveAspectRatio="none"
        role="img"
        aria-label={
          ariaLabel ||
          `Live throughput sparkline: current ${formatSpeed(latest)}, peak ${formatSpeed(peak)}`
        }
      >
        <defs>
          <linearGradient id={gradId} x1="0" y1="0" x2="0" y2="1">
            <stop offset="0%" stopColor="var(--status-downloading)" stopOpacity="0.28" />
            <stop offset="100%" stopColor="var(--status-downloading)" stopOpacity="0" />
          </linearGradient>
        </defs>
        {limitY !== null && (
          <line
            x1="0"
            y1={limitY}
            x2={vw}
            y2={limitY}
            stroke="var(--brand-primary)"
            strokeOpacity="0.55"
            strokeDasharray="4 4"
            strokeWidth="1.2"
          />
        )}
        <path d={areaPath} fill={`url(#${gradId})`} />
        <path
          d={linePath}
          fill="none"
          stroke={strokeColor}
          strokeWidth="2.2"
          strokeLinecap="round"
          strokeLinejoin="round"
          vectorEffect="non-scaling-stroke"
        />
        {latest > 0 && (
          <circle
            cx={lastX}
            cy={lastY}
            r="3.5"
            fill="var(--status-downloading)"
          />
        )}
      </svg>
    </div>
  );
};
