FROM pulumi/pulumi:3.284.0-nonroot@sha256:110a5bdd9062101222f91906db3c74e1dab7fbd779645246a422b0e8d140d2d2

# Clone the git repository
RUN git clone --depth 1 https://github.com/pulumi/examples.git /home/pulumi/examples

# Preinstall the plugins for the 'stack-readme-py' program
RUN pulumi install -C /home/pulumi/examples/stack-readme-py