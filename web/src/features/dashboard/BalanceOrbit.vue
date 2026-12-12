<template>
  <svg xmlns="http://www.w3.org/2000/svg" aria-hidden="true" preserveAspectRatio="xMaxYMid meet" viewBox="0 0 236 180" fill="none">
    <defs>
      <radialGradient id="nexus-orbit-haze">
        <stop stop-color="#2d94fe" stop-opacity=".8"/>
        <stop offset="1" stop-color="#2366ff" stop-opacity="0"/>
      </radialGradient>
      <radialGradient id="nexus-orbit-globe" cx=".22" cy=".91" r=".96">
        <stop stop-color="#0b2455"/>
        <stop offset=".57" stop-color="#133c91"/>
        <stop offset=".84" stop-color="#2569d8"/>
        <stop offset=".96" stop-color="#56b7fa"/>
        <stop offset="1" stop-color="#b2f4ff"/>
      </radialGradient>
      <linearGradient id="nexus-orbit-orbit">
        <stop stop-color="#5099ff" stop-opacity=".42"/>
        <stop offset=".68" stop-color="#a2edff"/>
        <stop offset="1" stop-color="#5695ff"/>
      </linearGradient>
      <pattern id="nexus-orbit-dots" width="11" height="11" patternUnits="userSpaceOnUse">
        <circle cx="4" cy="4" r=".88" fill="#91c6ff" opacity=".29"/>
      </pattern>
      <path id="nexus-orbit-star" d="M0 -6 Q.65 -.65 6 0 Q.65 .65 0 6 Q-.65 .65 -6 0 Q-.65 -.65 0 -6" fill="#d4f9ff"/>
    </defs>
    <circle cx="160" cy="73" r="128" fill="url(#nexus-orbit-haze)"/>
    <path fill="url(#nexus-orbit-dots)" d="M0 0h236v180H0z"/>
    <g transform="translate(161 76) rotate(-30)">
      <g stroke="#63b8ff">
        <ellipse rx="162" ry="49" opacity=".42" stroke-dasharray="2 6"/>
        <ellipse rx="120" ry="40" opacity=".52"/>
        <ellipse rx="86" ry="24" opacity=".75"/>
        <circle r="62" opacity=".4" stroke-dasharray="1 5"/>
      </g>
      <circle r="57" stroke="#8ed2ff" stroke-dasharray=".7 4" stroke-width="3" opacity=".56" />
      <circle r="47" fill="url(#nexus-orbit-globe)" stroke="#9ddcff" stroke-opacity=".43"/>
      <g stroke="#90d6ff" stroke-width=".85" opacity=".35">
        <ellipse rx="21" ry="47"/>
        <ellipse rx="37" ry="47"/>
        <path d="M0 -47V47M-47 0H47M-40 -24Q0 -16 40 -24M-40 24Q0 16 40 24M-27 -38Q0 -32 27 -38M-27 38Q0 32 27 38"/>
      </g>
      <path d="M-86 0a86 24 0 0 0 172 0" stroke="url(#nexus-orbit-orbit)" stroke-width="2"/>
      <path d="M-120 0a120 40 0 0 0 240 0" stroke="url(#nexus-orbit-orbit)" opacity=".75"/>
      <circle cx="-64" cy="16" r="8" fill="#63f7ed" opacity=".21"/>
      <circle cx="-64" cy="16" r="3.5" fill="#77f5e3" stroke="#b7fff9"/>
      <circle cx="-109" cy="-17" r="2.5" fill="#7ebaff"/>
      <circle cx="81" cy="8" r="2.5" fill="#edfbff"/>
    </g>
    <use href="#nexus-orbit-star" x="91" y="37"/>
    <use href="#nexus-orbit-star" x="214" y="110"/>
    <circle cx="192" cy="13" r="1.5" fill="#6de4fa"/>
    <circle cx="72" cy="68" r="1.5" fill="#b4e9ff"/>
  </svg>
</template>
