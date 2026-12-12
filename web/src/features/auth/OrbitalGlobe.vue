<script setup lang="ts">
// 使用固定坐标，缩放与切换主题时保持星图稳定。
const stars = Array.from({ length: 80 }, (_, i) => ({
  x: (i * 373 + i * i * 13) % 520, y: (i * 269 + i * i * 7) % 394,
  r: i % 9 === 0 ? 1.5 : .75
}));
</script>

<template>
  <svg viewBox="0 0 520 394" aria-hidden="true" fill="none">
    <defs>
      <radialGradient id="orbit-haze">
        <stop stop-color="#1662ff" stop-opacity=".86"/>
        <stop offset=".62" stop-color="#1552de" stop-opacity=".4"/>
        <stop offset="1" stop-color="#133fa9" stop-opacity="0"/>
      </radialGradient>
      <radialGradient id="orbit-core" cx=".69" cy=".28" r=".79">
        <stop stop-color="#619dff"/>
        <stop offset=".44" stop-color="#1b64ee"/>
        <stop offset=".78" stop-color="#103688"/>
        <stop offset="1" stop-color="#0c2354"/>
      </radialGradient>
      <linearGradient id="orbit-trail" x2=".88" y2=".4">
        <stop stop-color="#628fff" stop-opacity=".25"/>
        <stop offset=".55" stop-color="#60b7ff"/>
        <stop offset="1" stop-color="#95fff5"/>
      </linearGradient>
      <pattern id="orbit-mesh" width="5" height="5" patternUnits="userSpaceOnUse">
        <circle r=".92" cx="2" cy="2" fill="#c3f9ff" opacity=".63"/>
      </pattern>
      <clipPath id="orbit-clip"><circle r="114"/></clipPath>
    </defs>
    <circle v-for="(s,i) in stars" :key="i" :cx="s.x" :cy="s.y" :r="s.r" fill="#a5ccff" :opacity=".3 + i % 6 / 10"/>
    <g transform="translate(260 196)">
      <circle r="225" fill="url(#orbit-haze)"/>
      <g stroke="#87b8ff" stroke-width=".8">
        <circle r="158" opacity=".28" stroke-dasharray="3 7"/>
        <circle r="196" opacity=".17"/>
        <ellipse rx="231" ry="65" transform="rotate(-21)" opacity=".65"/>
        <ellipse rx="186" ry="81" transform="rotate(40)" opacity=".52"/>
        <ellipse rx="172" ry="77" transform="rotate(-65)" opacity=".64"/>
      </g>
      <circle r="114" fill="url(#orbit-core)" stroke="#6aa7ff"/>
      <g clip-path="url(#orbit-clip)" transform="rotate(24)">
        <circle r="113" fill="url(#orbit-mesh)" opacity=".48"/>
        <g stroke="#a1e4ff" stroke-width=".7" opacity=".6">
          <ellipse v-for="i in 12" :key="i" :rx="114 * Math.sin(i * Math.PI / 26)" ry="114"/>
          <path v-for="i in 23" :key="'lat'+i"
            :d="`M-115 ${(i-12)*11}q115 ${(i-12)*-4+20} 230 0`"/>
        </g>
      </g>
      <g stroke="url(#orbit-trail)" stroke-width="1.6">
        <path d="M-231 0a231 65 0 0 0 462 0" transform="rotate(-21)"/>
        <path d="M-186 0a186 81 0 0 0 372 0" transform="rotate(40)"/>
        <path d="M-172 0a172 77 0 0 0 344 0" transform="rotate(-65)"/>
      </g>
      <g v-for="(p,i) in [[-179,110],[208,-60],[-90,-134],[72,125]]" :key="i" :transform="`translate(${p[0]} ${p[1]})`">
        <circle r="12" fill="#50dfff" opacity=".12"/>
        <circle r="6" fill="#8ceafa" opacity=".32"/>
        <circle r="3.2" fill="white"/>
      </g>
      <path d="M147-152q1 12 12 13-11 1-12 13-1-12-12-13 11-1 12-13ZM-164-63q1 9 9 10-8 1-9 10-1-9-9-10 8-1 9-10Z" fill="#eafaff"/>
    </g>
  </svg>
</template>
