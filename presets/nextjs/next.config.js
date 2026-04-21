/** @type {import('next').NextConfig} */
const nextConfig = {
    distDir: "dist", // This is the key for your Turbo automation
    trailingSlash: true,
    transpilePackages: ['@repo/ui'],
    output: 'standalone'
};

export default nextConfig;