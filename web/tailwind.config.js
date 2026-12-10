// 星穹算力台二代 Tailwind CSS 主题变量、标准精致字阶与高奢双主题阴影配置
/** @type {import('tailwindcss').Config} */
export default {
  darkMode: "class",
  content: ["./index.html", "./src/**/*.{vue,ts,tsx}"],
  theme: {
    extend: {
      fontFamily: {
        sans: [
          "-apple-system",
          "BlinkMacSystemFont",
          "PingFang SC",
          "Hiragino Sans GB",
          "Microsoft YaHei UI",
          "Microsoft YaHei",
          "Segoe UI",
          "sans-serif"
        ],
        mono: [
          "JetBrains Mono",
          "Cascadia Code",
          "Fira Code",
          "Consolas",
          "SFMono-Regular",
          "monospace"
        ]
      },
      fontSize: {
        // 对齐一代精致桌面信息密度（xs=12px / sm=14px / base=15px），大字护眼交由 --nexus-font-scale 无级放大
        xs: [
          "calc(0.75rem * var(--nexus-font-scale, 1))",
          { lineHeight: "calc(1.125rem * var(--nexus-font-scale, 1))" }
        ],
        sm: [
          "calc(0.875rem * var(--nexus-font-scale, 1))",
          { lineHeight: "calc(1.3125rem * var(--nexus-font-scale, 1))" }
        ],
        base: [
          "calc(0.9375rem * var(--nexus-font-scale, 1))",
          { lineHeight: "calc(1.45rem * var(--nexus-font-scale, 1))" }
        ],
        lg: [
          "calc(1.125rem * var(--nexus-font-scale, 1))",
          { lineHeight: "calc(1.65rem * var(--nexus-font-scale, 1))" }
        ],
        xl: [
          "calc(1.25rem * var(--nexus-font-scale, 1))",
          { lineHeight: "calc(1.75rem * var(--nexus-font-scale, 1))" }
        ],
        "2xl": [
          "calc(1.5rem * var(--nexus-font-scale, 1))",
          { lineHeight: "calc(2rem * var(--nexus-font-scale, 1))" }
        ],
        "3xl": [
          "calc(1.875rem * var(--nexus-font-scale, 1))",
          { lineHeight: "calc(2.25rem * var(--nexus-font-scale, 1))" }
        ],
        "4xl": [
          "calc(2.25rem * var(--nexus-font-scale, 1))",
          { lineHeight: "calc(2.6rem * var(--nexus-font-scale, 1))" }
        ]
      },
      colors: {
        // 完整 12 键语义色彩令牌（支持透明度修饰符，提供三级文字对比层级）
        nexus: {
          bg: "rgb(var(--nexus-bg-rgb) / <alpha-value>)",
          surface: "rgb(var(--nexus-surface-rgb) / <alpha-value>)",
          card: "rgb(var(--nexus-card-rgb) / <alpha-value>)",
          glass: "var(--nexus-glass-bg)",
          elevated: "rgb(var(--nexus-elevated-rgb) / <alpha-value>)",
          border:
            "rgb(var(--nexus-border-rgb) / calc(var(--nexus-border-alpha) * <alpha-value>))",
          "border-strong":
            "rgb(var(--nexus-border-rgb) / calc(var(--nexus-border-strong-alpha) * <alpha-value>))",
          text: "rgb(var(--nexus-text-rgb) / <alpha-value>)",
          secondary: "rgb(var(--nexus-secondary-rgb) / <alpha-value>)",
          muted: "rgb(var(--nexus-muted-rgb) / <alpha-value>)",
          accent: "rgb(var(--nexus-accent-rgb) / <alpha-value>)",
          "accent-soft": "var(--nexus-accent-soft)"
        }
      },
      opacity: {
        6: "0.06",
        8: "0.08",
        12: "0.12",
        18: "0.18",
        22: "0.22",
        92: "0.92",
        96: "0.96",
        98: "0.98"
      },
      boxShadow: {
        card: "var(--nexus-shadow-card)",
        "card-hover": "var(--nexus-shadow-card-hover)",
        glow: "var(--nexus-shadow-glow)",
        glass: "var(--nexus-shadow-glass)"
      }
    }
  },
  plugins: []
};
