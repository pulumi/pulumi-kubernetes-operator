FROM pulumi/pulumi:3.283.0-nonroot@sha256:ca3e43afef41b576231e0a50155923789468ef6f313f51db893931e24dc5d420

# Clone the git repository
RUN git clone --depth 1 https://github.com/pulumi/examples.git /home/pulumi/examples

# Preinstall the plugins for the 'stack-readme-py' program
RUN pulumi install -C /home/pulumi/examples/stack-readme-py