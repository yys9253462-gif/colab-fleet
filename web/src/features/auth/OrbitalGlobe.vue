<script setup lang="ts">
// 星点与轨道使用固定坐标，切换主题、窗口大小时画面保持稳定。
const stars = Array.from({ length: 96 }, (_, i) => ({
  x: (i * 373 + i * i * 13) % 520, y: (i * 269 + i * i * 7) % 394,
  r: i % 9 === 0 ? 1.5 : .85
}));

// 经纬线上的采样点按球面投影。合并成两条路径，避免为每个点创建 DOM。
function pointField(bright: boolean) {
  let path = "";
  for (let row = -28; row <= 28; row++) {
    const latitude = row * Math.PI / 60;
    const radius = 112 * Math.cos(latitude);
    const steps = Math.floor(radius * .62);
    for (let col = 0; col < steps; col++) {
      const lon = Math.PI * (col + .5) / steps;
      const wave = Math.sin(4 * lon + 3 * latitude) + Math.cos(7 * lon - 5 * latitude) + Math.sin(10 * latitude + lon);
      if ((wave > .12) !== bright) continue;
      const x = radius * Math.cos(lon);
      const y = 112 * Math.sin(latitude);
      path += `M${x.toFixed(1)} ${y.toFixed(1)}h.1`;
    }
  }
  return path;
}
const ocean = pointField(false);
const clusters = pointField(true);
</script>

<template>
  <svg viewBox="0 0 520 394" aria-hidden="true" fill="none">
    <defs>
      <radialGradient id="orbit-haze">
        <stop stop-color="#226aff" stop-opacity=".92"/>
        <stop offset=".52" stop-color="#195eff" stop-opacity=".41"/>
        <stop offset="1" stop-color="#1642bf" stop-opacity="0"/>
      </radialGradient>
      <radialGradient id="orbit-core" cx=".25" cy=".82" r=".88">
        <stop stop-color="#061a42"/>
        <stop offset=".5" stop-color="#0b3586"/>
        <stop offset=".8" stop-color="#1e68fa"/>
        <stop offset=".95" stop-color="#55abff"/>
        <stop offset="1" stop-color="#d3fbff"/>
      </radialGradient>
      <linearGradient id="orbit-trail" x2=".93" y2=".08">
        <stop stop-color="#347dff" stop-opacity=".12"/>
        <stop offset=".44" stop-color="#65c8ff"/>
        <stop offset=".82" stop-color="#b7fff7"/>
        <stop offset="1" stop-color="#3da6ff" stop-opacity=".48"/>
      </linearGradient>
      <linearGradient id="orbit-dust" x2=".6" y2="1">
        <stop stop-color="white"/>
        <stop offset="1" stop-color="#548fff"/>
      </linearGradient>
      <path id="orbital-flare" d="M0 -12Q1 -1 12 0Q1 1 0 12Q-1 1 -12 0Q-1 -1 0 -12" fill="#e2fbff"/>
    </defs>
    <circle v-for="(s,i) in stars" :key="i" :cx="s.x" :cy="s.y" :r="s.r" fill="#a5ccff" :opacity=".22 + i % 6 / 10"/>
    <g transform="translate(260 196)">
      <circle r="235" fill="url(#orbit-haze)"/>
      <g stroke="#87b8ff" stroke-width=".85">
        <circle r="157" opacity=".32" stroke-dasharray="2 8"/>
        <circle r="171" opacity=".22"/>
        <circle r="176" opacity=".36" stroke-width="5" stroke-dasharray=".7 12"/>
        <ellipse rx="248" ry="52" transform="rotate(-24)" opacity=".86"/>
        <ellipse rx="193" ry="66" transform="rotate(37)" opacity=".45"/>
        <ellipse rx="224" ry="72" transform="rotate(-24)" opacity=".5"/>
      </g>
      <g transform="rotate(15)">
        <circle r="114" fill="url(#orbit-core)" stroke="#92dbff"/>
        <g stroke-linecap="round">
          <path :d="ocean" stroke="url(#orbit-dust)" opacity=".42" stroke-width="1.2"/>
          <path :d="clusters" stroke="url(#orbit-dust)" opacity=".95" stroke-width="2.15"/>
        </g>
        <g stroke="#c3efff" opacity=".25" stroke-width=".8">
          <ellipse v-for="i in 5" :key="i" :rx="114 * Math.sin(i * Math.PI / 12)" ry="114"/>
          <ellipse v-for="i in 3" :key="'eq'+i" rx="114" :ry="i*18" />
        </g>
      </g>
      <g stroke="url(#orbit-trail)" stroke-linecap="round">
        <path d="M-248 0a248 52 0 0 0 496 0" stroke-width="2.2" transform="rotate(-24)"/>
        <path d="M-224 0a224 72 0 0 0 448 0" opacity=".78" transform="rotate(-24)"/>
        <path d="M-193 0a193 66 0 0 0 386 0" stroke-width="1.3" transform="rotate(37)"/>
      </g>
      <g v-for="(p,i) in [[-170,111],[206,-55],[-120,-122],[74,137]]" :key="i" :transform="`translate(${p[0]} ${p[1]})`">
        <circle class="pulse" r="12" fill="#4addff" opacity=".18" :style="{ animationDelay: i * -1.4 + 's' }"/>
        <circle r="6" fill="#8ceafa" opacity=".42"/>
        <circle r="3.4" fill="white"/>
      </g>
      <use href="#orbital-flare" x="141" y="-112"/>
      <use href="#orbital-flare" transform="translate(-178 -51) scale(.6)"/>
    </g>
  </svg>
</template>

<style scoped>
@media (prefers-reduced-motion: no-preference) {
  .pulse { animation: glint 6s ease-in-out infinite; transform-origin: center; transform-box: fill-box; }
}
@keyframes glint { 50% { opacity: .48; transform: scale(1.35); } }
</style>
