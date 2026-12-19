import React, { useId } from 'react';

export const BrandIcon: React.FC<{ size?: number; className?: string }> = ({ size = 32, className }) => {
  const uid = useId().replace(/:/g, '');
  const clipId = `nzbduck-sq-${uid}`;
  const gradId = `nzbduck-sh-${uid}`;
  return (
    <svg
      xmlns="http://www.w3.org/2000/svg"
      viewBox="0 0 128 128"
      width={size}
      height={size}
      fill="none"
      aria-hidden="true"
      className={className}
      style={{ flexShrink: 0, display: 'block' }}
    >
      <defs>
        <clipPath id={clipId}>
          <rect x="8" y="8" width="112" height="112" rx="26" />
        </clipPath>
        <linearGradient id={gradId} x1="58" y1="74" x2="118" y2="122" gradientUnits="userSpaceOnUse">
          <stop offset="0%" stopColor="#D48E06" stopOpacity="0.72" />
          <stop offset="100%" stopColor="#E6A80B" stopOpacity="0.52" />
        </linearGradient>
      </defs>
      <rect x="8" y="8" width="112" height="112" rx="26" fill="#FFD21F" />
      <g clipPath={`url(#${clipId})`}>
        <polygon points="97,76 126,105 126,126 65,126 35,96" fill={`url(#${gradId})`} />
      </g>
      <rect x="8" y="8" width="112" height="112" rx="26" stroke="#14171C" strokeWidth="6.5" />
      <ellipse cx="43.5" cy="56" rx="8.6" ry="9.8" fill="#14171C" />
      <circle cx="45.8" cy="53.5" r="3" fill="#FFFFFF" />
      <ellipse cx="84.5" cy="56" rx="8.6" ry="9.8" fill="#14171C" />
      <circle cx="82.2" cy="53.5" r="3" fill="#FFFFFF" />
      <polygon points="28,33 56.5,45.5 53.5,51.5 25,40.5" fill="#14171C" />
      <polygon points="100,33 71.5,45.5 74.5,51.5 103,40.5" fill="#14171C" />
      <path
        d="M43 92 C49 90 56 89.5 64 89.5 C72 89.5 79 90 85 92 C83 98.5 76 101.5 64 101.5 C52 101.5 45 98.5 43 92 Z"
        fill="#C2410C"
        stroke="#14171C"
        strokeWidth="4.8"
        strokeLinejoin="round"
      />
      <path
        d="M29 81.5 C29 74.5 36.5 73 44.5 70 C50.5 67.5 55.5 60 64 60 C72.5 60 77.5 67.5 83.5 70 C91.5 73 99 74.5 99 81.5 C99 90.5 91.5 96 81.5 94.5 C75.5 92.2 70 90.5 64 90.5 C58 90.5 52.5 92.2 46.5 94.5 C36.5 96 29 90.5 29 81.5 Z"
        fill="#F97316"
        stroke="#14171C"
        strokeWidth="5"
        strokeLinejoin="round"
      />
      <ellipse cx="56.8" cy="72.5" rx="2.1" ry="3" transform="rotate(14 56.8 72.5)" fill="#14171C" />
      <ellipse cx="71.2" cy="72.5" rx="2.1" ry="3" transform="rotate(-14 71.2 72.5)" fill="#14171C" />
    </svg>
  );
};

export const BrandWordmark: React.FC<{ className?: string }> = ({ className = 'brand-wordmark' }) => (
  <span className={className}>
    <span className="brand-wordmark-nzb">NZB</span>
    <span className="brand-wordmark-duck">duck</span>
  </span>
);

export const SpectrumBar: React.FC<{ active?: boolean; className?: string }> = ({
  active = false,
  className = '',
}) => (
  <div
    className={`spectrum-bar ${active ? 'active' : ''} ${className}`.trim()}
    aria-hidden="true"
  />
);
